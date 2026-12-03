package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"net/http"

	"modernc.org/sqlite" // pure-Go SQLite driver (no C compiler needed)
	sqlite3 "modernc.org/sqlite/lib"
)

// All money values are int64 paise (1 rupee = 100 paise). Never floats.

const schema = `
CREATE TABLE IF NOT EXISTS accounts (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    -- Database-level safety net: no code path can ever store a negative balance.
    balance    INTEGER NOT NULL DEFAULT 0 CHECK (balance >= 0),
    created_at TEXT    NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS transfers (
    id              INTEGER PRIMARY KEY AUTOINCREMENT,
    from_account_id INTEGER NOT NULL REFERENCES accounts(id),
    to_account_id   INTEGER NOT NULL REFERENCES accounts(id),
    amount          INTEGER NOT NULL CHECK (amount > 0),
    created_at      TEXT    NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CHECK (from_account_id <> to_account_id)
);
`

type Account struct {
	ID        int64  `json:"id"`
	Balance   int64  `json:"balance"`
	CreatedAt string `json:"created_at"`
}

type Transfer struct {
	ID            int64  `json:"id"`
	FromAccountID int64  `json:"from_account_id"`
	ToAccountID   int64  `json:"to_account_id"`
	Amount        int64  `json:"amount"`
	CreatedAt     string `json:"created_at"`
}

type TransferResult struct {
	Transfer    Transfer `json:"transfer"`
	FromAccount Account  `json:"from_account"`
	ToAccount   Account  `json:"to_account"`
}

// Store holds all database access and business rules for the wallet.
type Store struct {
	db *sql.DB
}

// OpenStore opens (or creates) the SQLite database file and creates the tables.
//
// Connection settings, and why:
//   - _txlock=immediate: every transaction starts with BEGIN IMMEDIATE, which
//     takes SQLite's write lock up front. Two transfers can never both read a
//     balance and then both write; the second one waits for the first to finish.
//   - busy_timeout(5000): a waiting transaction retries for up to 5 s instead
//     of failing at once with "database is locked".
//   - journal_mode(WAL): readers are not blocked while a writer is active.
//   - foreign_keys(1): SQLite does not enforce REFERENCES unless told to.
func OpenStore(path string) (*Store, error) {
	dsn := path + "?_txlock=immediate" +
		"&_pragma=busy_timeout(5000)" +
		"&_pragma=journal_mode(WAL)" +
		"&_pragma=foreign_keys(1)"

	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("create schema: %w", err)
	}
	return &Store{db: db}, nil
}

func (s *Store) Close() error { return s.db.Close() }

// isBusy reports whether err is SQLite's SQLITE_BUSY ("database is locked"),
// i.e. a transaction waited longer than busy_timeout for the write lock.
func isBusy(err error) bool {
	var sqErr *sqlite.Error
	// The low byte is the primary result code; extended codes add high bits.
	return errors.As(err, &sqErr) && sqErr.Code()&0xff == sqlite3.SQLITE_BUSY
}

// queryer is satisfied by both *sql.DB and *sql.Tx.
type queryer interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func getAccount(ctx context.Context, q queryer, id int64, label string) (Account, error) {
	var a Account
	err := q.QueryRowContext(ctx,
		`SELECT id, balance, created_at FROM accounts WHERE id = ?`, id,
	).Scan(&a.ID, &a.Balance, &a.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return Account{}, notFound(fmt.Sprintf("%s %d not found", label, id))
	}
	return a, err
}

// withTx runs fn inside one transaction: commit if fn succeeds, roll back if
// it returns an error. This is what makes a transfer all-or-nothing.
func (s *Store) withTx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil) // BEGIN IMMEDIATE, because of _txlock=immediate
	if err != nil {
		return err
	}
	defer tx.Rollback() // no-op if Commit already succeeded

	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// ensureCreditFits stops int64 overflow when adding money to an account.
func ensureCreditFits(a Account, amount int64) error {
	if a.Balance > math.MaxInt64-amount {
		return &apiError{http.StatusUnprocessableEntity, "BALANCE_LIMIT_EXCEEDED",
			fmt.Sprintf("Account %d balance would exceed the maximum allowed", a.ID)}
	}
	return nil
}

func (s *Store) CreateAccount(ctx context.Context) (Account, error) {
	var a Account
	err := s.db.QueryRowContext(ctx,
		`INSERT INTO accounts DEFAULT VALUES RETURNING id, balance, created_at`,
	).Scan(&a.ID, &a.Balance, &a.CreatedAt)
	return a, err
}

func (s *Store) GetAccount(ctx context.Context, id int64) (Account, error) {
	return getAccount(ctx, s.db, id, "Account")
}

func (s *Store) Deposit(ctx context.Context, id, amount int64) (Account, error) {
	var result Account
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		acc, err := getAccount(ctx, tx, id, "Account")
		if err != nil {
			return err
		}
		if err := ensureCreditFits(acc, amount); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE accounts SET balance = balance + ? WHERE id = ?`, amount, id); err != nil {
			return err
		}
		result, err = getAccount(ctx, tx, id, "Account")
		return err
	})
	return result, err
}

// Transfer moves amount paise from one account to another, atomically.
func (s *Store) Transfer(ctx context.Context, fromID, toID, amount int64) (TransferResult, error) {
	var result TransferResult
	err := s.withTx(ctx, func(tx *sql.Tx) error {
		if _, err := getAccount(ctx, tx, fromID, "Source account"); err != nil {
			return err
		}
		to, err := getAccount(ctx, tx, toID, "Destination account")
		if err != nil {
			return err
		}
		if err := ensureCreditFits(to, amount); err != nil {
			return err
		}

		// Guarded debit: the balance check and the subtraction are ONE
		// statement, so there is no gap between "check" and "write" in which
		// another request could spend the same money. If the sender cannot
		// cover the amount, zero rows change.
		res, err := tx.ExecContext(ctx,
			`UPDATE accounts SET balance = balance - ? WHERE id = ? AND balance >= ?`,
			amount, fromID, amount)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n == 0 {
			// Returning an error makes withTx roll back: nothing is written.
			return &apiError{http.StatusUnprocessableEntity, "INSUFFICIENT_FUNDS",
				fmt.Sprintf("Account %d has insufficient funds for this transfer", fromID)}
		}

		if _, err := tx.ExecContext(ctx,
			`UPDATE accounts SET balance = balance + ? WHERE id = ?`, amount, toID); err != nil {
			return err
		}

		t := &result.Transfer
		if err := tx.QueryRowContext(ctx,
			`INSERT INTO transfers (from_account_id, to_account_id, amount) VALUES (?, ?, ?)
			 RETURNING id, from_account_id, to_account_id, amount, created_at`,
			fromID, toID, amount,
		).Scan(&t.ID, &t.FromAccountID, &t.ToAccountID, &t.Amount, &t.CreatedAt); err != nil {
			return err
		}

		if result.FromAccount, err = getAccount(ctx, tx, fromID, "Source account"); err != nil {
			return err
		}
		result.ToAccount, err = getAccount(ctx, tx, toID, "Destination account")
		return err
	})
	return result, err
}
