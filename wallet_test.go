package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// ---------- test helpers ----------

// newTestApp gives each test its own fresh SQLite file in a temp directory,
// so tests never share state and exercise the same code path as production.
func newTestApp(t *testing.T) (http.Handler, *Store) {
	t.Helper()
	store, err := OpenStore(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { store.Close() }) // runs before TempDir removal
	return newRouter(store), store
}

// call sends a request to the handler and decodes the JSON response into out
// (if out is non-nil). It returns the HTTP status code.
func call(t *testing.T, h http.Handler, method, path, body string, out any) int {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if out != nil {
		if err := json.Unmarshal(rec.Body.Bytes(), out); err != nil {
			t.Fatalf("%s %s: decode response %q: %v", method, path, rec.Body.String(), err)
		}
	}
	return rec.Code
}

type errorBody struct {
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func createAccount(t *testing.T, h http.Handler) Account {
	t.Helper()
	var a Account
	if code := call(t, h, "POST", "/accounts", "", &a); code != http.StatusCreated {
		t.Fatalf("create account: status %d", code)
	}
	return a
}

func deposit(t *testing.T, h http.Handler, id, amount int64) {
	t.Helper()
	body := fmt.Sprintf(`{"amount":%d}`, amount)
	if code := call(t, h, "POST", fmt.Sprintf("/accounts/%d/deposits", id), body, nil); code != http.StatusOK {
		t.Fatalf("deposit: status %d", code)
	}
}

func balance(t *testing.T, h http.Handler, id int64) int64 {
	t.Helper()
	var a Account
	if code := call(t, h, "GET", fmt.Sprintf("/accounts/%d", id), "", &a); code != http.StatusOK {
		t.Fatalf("get account %d: status %d", id, code)
	}
	return a.Balance
}

func transferBody(from, to, amount int64) string {
	return fmt.Sprintf(`{"from_account_id":%d,"to_account_id":%d,"amount":%d}`, from, to, amount)
}

func countTransfers(t *testing.T, s *Store) int {
	t.Helper()
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM transfers`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// ---------- required tests ----------

func TestCreateAccount(t *testing.T) {
	h, _ := newTestApp(t)

	a := createAccount(t, h)

	if a.ID <= 0 {
		t.Errorf("expected positive id, got %d", a.ID)
	}
	if a.Balance != 0 {
		t.Errorf("new account balance = %d, want 0", a.Balance)
	}
	if b := createAccount(t, h); b.ID == a.ID {
		t.Errorf("two accounts got the same id %d", a.ID)
	}
}

func TestDeposit(t *testing.T) {
	h, _ := newTestApp(t)
	a := createAccount(t, h)

	var got Account
	code := call(t, h, "POST", fmt.Sprintf("/accounts/%d/deposits", a.ID), `{"amount":10050}`, &got)

	if code != http.StatusOK {
		t.Fatalf("status = %d, want 200", code)
	}
	if got.Balance != 10050 {
		t.Errorf("balance after deposit = %d, want 10050", got.Balance)
	}

	deposit(t, h, a.ID, 50) // deposits add up
	if b := balance(t, h, a.ID); b != 10100 {
		t.Errorf("balance after second deposit = %d, want 10100", b)
	}
}

func TestReadBalance(t *testing.T) {
	h, _ := newTestApp(t)
	a := createAccount(t, h)
	deposit(t, h, a.ID, 777)

	if b := balance(t, h, a.ID); b != 777 {
		t.Errorf("balance = %d, want 777", b)
	}

	var e errorBody
	if code := call(t, h, "GET", "/accounts/9999", "", &e); code != http.StatusNotFound {
		t.Errorf("missing account: status = %d, want 404", code)
	}
	if e.Error.Code != "NOT_FOUND" {
		t.Errorf("missing account: code = %q, want NOT_FOUND", e.Error.Code)
	}
}

func TestTransferSuccess(t *testing.T) {
	h, s := newTestApp(t)
	from := createAccount(t, h)
	to := createAccount(t, h)
	deposit(t, h, from.ID, 10000) // ₹100.00

	var res TransferResult
	code := call(t, h, "POST", "/transfers", transferBody(from.ID, to.ID, 2550), &res)

	if code != http.StatusCreated {
		t.Fatalf("status = %d, want 201", code)
	}
	if res.FromAccount.Balance != 7450 || res.ToAccount.Balance != 2550 {
		t.Errorf("response balances = %d / %d, want 7450 / 2550",
			res.FromAccount.Balance, res.ToAccount.Balance)
	}
	// Check the stored state too, not just the response.
	if b := balance(t, h, from.ID); b != 7450 {
		t.Errorf("sender balance = %d, want 7450", b)
	}
	if b := balance(t, h, to.ID); b != 2550 {
		t.Errorf("receiver balance = %d, want 2550", b)
	}
	if n := countTransfers(t, s); n != 1 {
		t.Errorf("transfer records = %d, want 1", n)
	}
}

func TestTransferRejectedInsufficientFunds(t *testing.T) {
	h, s := newTestApp(t)
	from := createAccount(t, h)
	to := createAccount(t, h)
	deposit(t, h, from.ID, 1000)
	deposit(t, h, to.ID, 500)

	var e errorBody
	code := call(t, h, "POST", "/transfers", transferBody(from.ID, to.ID, 1001), &e)

	if code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422", code)
	}
	if e.Error.Code != "INSUFFICIENT_FUNDS" {
		t.Errorf("error code = %q, want INSUFFICIENT_FUNDS", e.Error.Code)
	}

	// The rejected transfer must not change EITHER balance, nor leave a record.
	if b := balance(t, h, from.ID); b != 1000 {
		t.Errorf("sender balance changed: %d, want 1000", b)
	}
	if b := balance(t, h, to.ID); b != 500 {
		t.Errorf("receiver balance changed: %d, want 500", b)
	}
	if n := countTransfers(t, s); n != 0 {
		t.Errorf("transfer records = %d, want 0", n)
	}
}

// ---------- extra coverage ----------

func TestTransferBoundaryExactBalance(t *testing.T) {
	h, _ := newTestApp(t)
	from := createAccount(t, h)
	to := createAccount(t, h)
	deposit(t, h, from.ID, 1000)

	// Spending the whole balance is allowed; balance may reach exactly 0.
	if code := call(t, h, "POST", "/transfers", transferBody(from.ID, to.ID, 1000), nil); code != http.StatusCreated {
		t.Fatalf("status = %d, want 201", code)
	}
	if b := balance(t, h, from.ID); b != 0 {
		t.Errorf("sender balance = %d, want 0", b)
	}
}

func TestTransferMissingAccount(t *testing.T) {
	h, _ := newTestApp(t)
	a := createAccount(t, h)
	deposit(t, h, a.ID, 1000)

	for name, body := range map[string]string{
		"missing destination": transferBody(a.ID, 9999, 100),
		"missing source":      transferBody(9999, a.ID, 100),
	} {
		var e errorBody
		if code := call(t, h, "POST", "/transfers", body, &e); code != http.StatusNotFound {
			t.Errorf("%s: status = %d, want 404", name, code)
		}
	}
	if b := balance(t, h, a.ID); b != 1000 {
		t.Errorf("balance changed after failed transfers: %d, want 1000", b)
	}
}

func TestValidation(t *testing.T) {
	h, _ := newTestApp(t)
	a := createAccount(t, h)
	b := createAccount(t, h)
	deposit(t, h, a.ID, 1000)
	depositPath := fmt.Sprintf("/accounts/%d/deposits", a.ID)

	cases := []struct {
		name, method, path, body string
	}{
		{"zero amount", "POST", depositPath, `{"amount":0}`},
		{"negative amount", "POST", depositPath, `{"amount":-100}`},
		{"float amount", "POST", depositPath, `{"amount":10.5}`},
		{"string amount", "POST", depositPath, `{"amount":"100"}`},
		{"null amount", "POST", depositPath, `{"amount":null}`},
		{"missing amount", "POST", depositPath, `{}`},
		{"unknown field", "POST", depositPath, `{"ammount":100}`},
		{"malformed json", "POST", depositPath, `{"amount":`},
		{"empty body", "POST", depositPath, ``},
		{"non-numeric id", "GET", "/accounts/abc", ``},
		{"zero id", "GET", "/accounts/0", ``},
		{"same account transfer", "POST", "/transfers", transferBody(a.ID, a.ID, 100)},
		{"transfer zero amount", "POST", "/transfers", transferBody(a.ID, b.ID, 0)},
		{"transfer missing ids", "POST", "/transfers", `{"amount":100}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var e errorBody
			if code := call(t, h, tc.method, tc.path, tc.body, &e); code != http.StatusBadRequest {
				t.Errorf("status = %d, want 400 (body %+v)", code, e)
			}
			if e.Error.Code == "" || e.Error.Message == "" {
				t.Errorf("error response missing code/message: %+v", e)
			}
		})
	}

	// None of the rejected requests may have touched the balances.
	if got := balance(t, h, a.ID); got != 1000 {
		t.Errorf("balance a = %d, want 1000", got)
	}
	if got := balance(t, h, b.ID); got != 0 {
		t.Errorf("balance b = %d, want 0", got)
	}
}

func TestOversizedBodyRejected(t *testing.T) {
	h, _ := newTestApp(t)
	a := createAccount(t, h)
	path := fmt.Sprintf("/accounts/%d/deposits", a.ID)

	// A valid object followed by >10 KB of padding must be 413, not accepted
	// and not a misleading 400.
	body := `{"amount":100}` + strings.Repeat(" ", 20_000)
	var e errorBody
	if code := call(t, h, "POST", path, body, &e); code != http.StatusRequestEntityTooLarge {
		t.Errorf("status = %d, want 413 (%+v)", code, e)
	}
	if b := balance(t, h, a.ID); b != 0 {
		t.Errorf("balance = %d, want 0", b)
	}
}

func TestWrongMethodReturns405(t *testing.T) {
	h, _ := newTestApp(t)
	var e errorBody
	if code := call(t, h, "GET", "/transfers", "", &e); code != http.StatusMethodNotAllowed {
		t.Errorf("status = %d, want 405", code)
	}
	if e.Error.Code != "METHOD_NOT_ALLOWED" {
		t.Errorf("code = %q, want METHOD_NOT_ALLOWED", e.Error.Code)
	}
	if code := call(t, h, "GET", "/no-such-route", "", &e); code != http.StatusNotFound {
		t.Errorf("unknown route: status = %d, want 404", code)
	}
}

// ---------- concurrency ----------

// 200 goroutines each try to move 10 paise out of an account holding 1000
// paise, all at the same time. Exactly 100 must succeed and 100 must be
// rejected. If the check-then-debit were racy, more than 100 could succeed
// (double spend) or the balance could go negative.
func TestConcurrentTransfersNoDoubleSpend(t *testing.T) {
	h, s := newTestApp(t)
	from := createAccount(t, h)
	to := createAccount(t, h)
	deposit(t, h, from.ID, 1000)

	const workers = 200
	codes := make(chan int, workers)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start // release all goroutines together to maximise contention
			codes <- call(t, h, "POST", "/transfers", transferBody(from.ID, to.ID, 10), nil)
		}()
	}
	close(start)
	wg.Wait()
	close(codes)

	counts := map[int]int{}
	for c := range codes {
		counts[c]++
	}
	if counts[http.StatusCreated] != 100 || counts[http.StatusUnprocessableEntity] != 100 {
		t.Errorf("status counts = %v, want 100 x 201 and 100 x 422", counts)
	}
	if b := balance(t, h, from.ID); b != 0 {
		t.Errorf("sender balance = %d, want 0", b)
	}
	if b := balance(t, h, to.ID); b != 1000 {
		t.Errorf("receiver balance = %d, want 1000", b)
	}
	if n := countTransfers(t, s); n != 100 {
		t.Errorf("transfer records = %d, want 100", n)
	}
}

// Many goroutines move money back and forth between two accounts at once.
// Whatever the interleaving, total money must stay constant: transfers may
// neither create nor destroy money.
func TestConcurrentTransfersConserveMoney(t *testing.T) {
	h, _ := newTestApp(t)
	a := createAccount(t, h)
	b := createAccount(t, h)
	deposit(t, h, a.ID, 5000)
	deposit(t, h, b.ID, 5000)

	var wg sync.WaitGroup
	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			from, to := a.ID, b.ID
			if i%2 == 1 {
				from, to = b.ID, a.ID
			}
			code := call(t, h, "POST", "/transfers", transferBody(from, to, int64(37+i)), nil)
			if code != http.StatusCreated && code != http.StatusUnprocessableEntity {
				t.Errorf("unexpected status %d", code)
			}
		}(i)
	}
	wg.Wait()

	ba, bb := balance(t, h, a.ID), balance(t, h, b.ID)
	if ba < 0 || bb < 0 {
		t.Errorf("negative balance: a=%d b=%d", ba, bb)
	}
	if ba+bb != 10000 {
		t.Errorf("total money = %d, want 10000 (a=%d b=%d)", ba+bb, ba, bb)
	}
}
