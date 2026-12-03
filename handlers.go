package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
)

// apiError is an error that maps directly to an HTTP response.
// Code is a stable machine-readable string; Message is for humans.
type apiError struct {
	Status  int
	Code    string
	Message string
}

func (e *apiError) Error() string { return e.Message }

func badRequest(msg string) *apiError {
	return &apiError{http.StatusBadRequest, "VALIDATION_ERROR", msg}
}

func notFound(msg string) *apiError {
	return &apiError{http.StatusNotFound, "NOT_FOUND", msg}
}

// handlerFunc lets handlers return an error; errorHandler turns it into JSON.
type handlerFunc func(w http.ResponseWriter, r *http.Request) error

func newRouter(s *Store) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("POST /accounts", handle(createAccountHandler(s)))
	mux.Handle("GET /accounts/{id}", handle(getAccountHandler(s)))
	mux.Handle("POST /accounts/{id}/deposits", handle(depositHandler(s)))
	mux.Handle("POST /transfers", handle(transferHandler(s)))

	// Known path, wrong method (e.g. GET /transfers): 405 instead of 404.
	mux.Handle("/accounts", methodNotAllowed("POST"))
	mux.Handle("/accounts/{id}", methodNotAllowed("GET"))
	mux.Handle("/accounts/{id}/deposits", methodNotAllowed("POST"))
	mux.Handle("/transfers", methodNotAllowed("POST"))

	mux.Handle("/", handle(func(w http.ResponseWriter, r *http.Request) error {
		return notFound(fmt.Sprintf("Route %s %s not found", r.Method, r.URL.Path))
	}))
	return mux
}

func methodNotAllowed(allow string) http.Handler {
	return handle(func(w http.ResponseWriter, r *http.Request) error {
		w.Header().Set("Allow", allow)
		return &apiError{http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED",
			fmt.Sprintf("Method %s not allowed on %s", r.Method, r.URL.Path)}
	})
}

func handle(h handlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		err := h(w, r)
		if err == nil {
			return
		}
		var apiErr *apiError
		if isBusy(err) {
			// Lock wait exceeded busy_timeout under heavy contention. Nothing
			// was written (the transaction rolled back), so retrying is safe.
			apiErr = &apiError{http.StatusServiceUnavailable, "BUSY", "Server is busy, please retry"}
		} else if !errors.As(err, &apiErr) {
			// Unexpected error: log details server-side, never leak them.
			log.Printf("internal error on %s %s: %v", r.Method, r.URL.Path, err)
			apiErr = &apiError{http.StatusInternalServerError, "INTERNAL_ERROR", "Internal server error"}
		}
		writeJSON(w, apiErr.Status, map[string]any{
			"error": map[string]string{"code": apiErr.Code, "message": apiErr.Message},
		})
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// ---------- handlers ----------

func createAccountHandler(s *Store) handlerFunc {
	return func(w http.ResponseWriter, r *http.Request) error {
		acc, err := s.CreateAccount(r.Context())
		if err != nil {
			return err
		}
		writeJSON(w, http.StatusCreated, acc)
		return nil
	}
}

func getAccountHandler(s *Store) handlerFunc {
	return func(w http.ResponseWriter, r *http.Request) error {
		id, err := parseID(r.PathValue("id"))
		if err != nil {
			return err
		}
		acc, err := s.GetAccount(r.Context(), id)
		if err != nil {
			return err
		}
		writeJSON(w, http.StatusOK, acc)
		return nil
	}
}

type depositRequest struct {
	Amount int64 `json:"amount"`
}

func depositHandler(s *Store) handlerFunc {
	return func(w http.ResponseWriter, r *http.Request) error {
		id, err := parseID(r.PathValue("id"))
		if err != nil {
			return err
		}
		var req depositRequest
		if err := decodeJSON(w, r, &req); err != nil {
			return err
		}
		if err := requirePositive(req.Amount, "amount"); err != nil {
			return err
		}
		acc, err := s.Deposit(r.Context(), id, req.Amount)
		if err != nil {
			return err
		}
		writeJSON(w, http.StatusOK, acc)
		return nil
	}
}

type transferRequest struct {
	FromAccountID int64 `json:"from_account_id"`
	ToAccountID   int64 `json:"to_account_id"`
	Amount        int64 `json:"amount"`
}

func transferHandler(s *Store) handlerFunc {
	return func(w http.ResponseWriter, r *http.Request) error {
		var req transferRequest
		if err := decodeJSON(w, r, &req); err != nil {
			return err
		}
		if err := requirePositive(req.FromAccountID, "from_account_id"); err != nil {
			return err
		}
		if err := requirePositive(req.ToAccountID, "to_account_id"); err != nil {
			return err
		}
		if err := requirePositive(req.Amount, "amount"); err != nil {
			return err
		}
		if req.FromAccountID == req.ToAccountID {
			return badRequest("from_account_id and to_account_id must be different")
		}
		result, err := s.Transfer(r.Context(), req.FromAccountID, req.ToAccountID, req.Amount)
		if err != nil {
			return err
		}
		writeJSON(w, http.StatusCreated, result)
		return nil
	}
}

// ---------- validation helpers ----------

func parseID(raw string) (int64, error) {
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id <= 0 {
		return 0, badRequest("account id must be a positive integer")
	}
	return id, nil
}

// requirePositive also catches missing fields and JSON null: both decode to 0.
func requirePositive(v int64, field string) error {
	if v <= 0 {
		return badRequest(field + " must be a positive integer")
	}
	return nil
}

const maxBodyBytes = 10 << 10 // 10 KB is plenty for these small requests

// decodeJSON strictly decodes the body into dst. Decoding into int64 fields
// means "100" (string) and 10.5 (float) are rejected, never silently coerced.
func decodeJSON(w http.ResponseWriter, r *http.Request, dst any) error {
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields() // catches typos like "ammount"

	if err := dec.Decode(dst); err != nil {
		return decodeError(err)
	}
	// Reject trailing data such as `{"amount":1}{"amount":2}`.
	switch err := dec.Decode(&struct{}{}); {
	case err == io.EOF:
		return nil
	case err == nil:
		return badRequest("request body must contain a single JSON object")
	default:
		return decodeError(err) // e.g. body too large, or trailing garbage
	}
}

// decodeError turns a json/body-reading error into a client-facing apiError.
func decodeError(err error) error {
	var typeErr *json.UnmarshalTypeError
	var maxErr *http.MaxBytesError
	switch {
	case errors.As(err, &typeErr):
		if typeErr.Field == "" {
			return badRequest("request body must be a JSON object")
		}
		return badRequest(typeErr.Field + " must be a positive integer")
	case errors.As(err, &maxErr):
		return &apiError{http.StatusRequestEntityTooLarge, "PAYLOAD_TOO_LARGE", "request body is too large"}
	case errors.Is(err, io.EOF):
		return badRequest("request body must not be empty")
	case strings.HasPrefix(err.Error(), "json: unknown field "):
		return badRequest("unknown field " + strings.TrimPrefix(err.Error(), "json: unknown field "))
	default:
		return &apiError{http.StatusBadRequest, "INVALID_JSON", "request body is not valid JSON"}
	}
}
