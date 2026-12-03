# Wallet API

A small wallet service written in Go. It supports creating accounts, depositing money, reading balances, and transferring money between accounts. Transfers are atomic, and they never let a balance go negative, even when many requests arrive at the same time.

- **Language:** Go (standard library `net/http`, no web framework)
- **Database:** SQLite, through [`modernc.org/sqlite`](https://pkg.go.dev/modernc.org/sqlite) (pure Go, so no C compiler is needed)
- **Money:** always an integer number of **paise** (`int64`). ₹10.50 is `1050`. Floating-point numbers are never used for money.

## Requirements

- Go **1.26 or newer** (`go version` to check). Download it from https://go.dev/dl/.

The first build downloads the single dependency (the SQLite driver), so it needs internet access once.

## Run

```bash
go run .
```

The server listens on `http://localhost:8080` and stores data in `wallet.db` in the current folder. The data survives restarts. Press `Ctrl+C` to stop; the server finishes requests that are already in progress before it exits.

| Environment variable | Default | Meaning |
|---|---|---|
| `PORT` | `8080` | HTTP port |
| `DB_PATH` | `wallet.db` | SQLite database file |

To build a binary instead: `go build -o wallet .` and then `./wallet` (on Windows: `go build -o wallet.exe .` and `.\wallet.exe`).

## Test

```bash
go test ./...
```

Add `-v` to see each test. Every test uses its own temporary database file, so tests do not affect each other or your `wallet.db`. The two concurrency tests take a few seconds each.

## API

All request and response bodies are JSON. All amounts are integers in paise.

The examples use `curl` with bash syntax (macOS, Linux, Git Bash). In Windows PowerShell, `curl` is an alias for `Invoke-WebRequest`. Type `curl.exe` instead, and write the request body on one line.

### Create an account

```
POST /accounts
```

```bash
curl -X POST http://localhost:8080/accounts
```

`201 Created`

```json
{"id": 1, "balance": 0, "created_at": "2026-12-03 11:24:56"}
```

### Read an account balance

```
GET /accounts/{id}
```

```bash
curl http://localhost:8080/accounts/1
```

`200 OK`

```json
{"id": 1, "balance": 10000, "created_at": "2026-12-03 11:24:56"}
```

### Deposit money

```
POST /accounts/{id}/deposits
```

```bash
curl -X POST http://localhost:8080/accounts/1/deposits \
  -H "Content-Type: application/json" \
  -d '{"amount": 10000}'
```

`200 OK`. The response is the updated account.

```json
{"id": 1, "balance": 10000, "created_at": "2026-12-03 11:24:56"}
```

### Transfer money

```
POST /transfers
```

```bash
curl -X POST http://localhost:8080/transfers \
  -H "Content-Type: application/json" \
  -d '{"from_account_id": 1, "to_account_id": 2, "amount": 2500}'
```

`201 Created`

```json
{
  "transfer":     {"id": 1, "from_account_id": 1, "to_account_id": 2, "amount": 2500, "created_at": "2026-12-03 11:24:56"},
  "from_account": {"id": 1, "balance": 7500, "created_at": "2026-12-03 11:24:56"},
  "to_account":   {"id": 2, "balance": 2500, "created_at": "2026-12-03 11:24:56"}
}
```

### Errors

Every error has the same shape. `code` is stable and meant for programs; `message` is meant for people.

```json
{"error": {"code": "INSUFFICIENT_FUNDS", "message": "Account 2 has insufficient funds for this transfer"}}
```

| Status | `code` | When |
|---|---|---|
| 400 | `VALIDATION_ERROR` | Amount or id is missing, zero, negative, a decimal, or a string; unknown field; empty body; transfer to the same account |
| 400 | `INVALID_JSON` | Body is not valid JSON |
| 404 | `NOT_FOUND` | Account does not exist, or unknown route |
| 405 | `METHOD_NOT_ALLOWED` | Known path, wrong HTTP method |
| 413 | `PAYLOAD_TOO_LARGE` | Body is larger than 10 KB |
| 422 | `INSUFFICIENT_FUNDS` | Sender's balance is lower than the amount |
| 422 | `BALANCE_LIMIT_EXCEEDED` | The credit would overflow the receiver's balance |
| 503 | `BUSY` | Database lock wait timed out under heavy load. Nothing was written, so retrying is safe |
| 500 | `INTERNAL_ERROR` | Unexpected error. Details are logged on the server only |

Inputs are validated strictly: `"amount": "100"` and `"amount": 10.5` are rejected, not converted, so a client bug cannot silently move a different amount.

## How transfers stay correct

A transfer runs inside one database transaction:

1. `BEGIN IMMEDIATE` takes SQLite's write lock at the start. Any other transfer waits until this one commits or rolls back, so two transfers can never interleave.
2. Check that both accounts exist (otherwise `404`).
3. Debit the sender with a guarded update:
   ```sql
   UPDATE accounts SET balance = balance - ? WHERE id = ? AND balance >= ?
   ```
   The balance check and the subtraction are a single statement. If the sender cannot cover the amount, no row changes, and the API returns `422`.
4. Credit the receiver.
5. Insert a row in the `transfers` table.
6. Commit. If any step fails, the whole transaction is rolled back, so either both balances change or neither does.

As a final safety net, the `accounts` table has `CHECK (balance >= 0)`, so the database itself refuses a negative balance.

The concurrency tests prove this: 200 simultaneous transfers of 10 paise from an account holding 1000 paise produce exactly 100 successes and 100 rejections, with no money created or lost.

## Project structure

```
main.go         Server start-up, configuration, graceful shutdown
handlers.go     Routes, request validation, JSON error responses
store.go        Database schema, transactions, business rules
wallet_test.go  Automated tests (functional, validation, concurrency)
```

## Known limitations

This is a scoped take-home exercise. A production version would add:

- **Authentication and authorization.** Currently any caller can move money from any account.
- **Idempotency keys** on `POST /transfers`, so a retried request cannot transfer twice.
- **A full ledger.** Deposits are not recorded as entries; only transfers are. Double-entry records would let every balance be rebuilt from history.
- **Pagination of transaction history**, rate limiting, request logging and metrics.
- **A server database** such as PostgreSQL with row-level locks (`SELECT ... FOR UPDATE`) for many concurrent writers. SQLite allows one writer at a time, which is correct but limits throughput.
