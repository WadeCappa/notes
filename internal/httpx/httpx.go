// Package httpx holds the small amount of HTTP plumbing the domain packages
// share: JSON encoding, a status-carrying error type, and the middleware the
// server is wrapped in. It deliberately knows nothing about notes so that the
// domain packages can depend on it without a cycle.
package httpx

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"time"

	"github.com/WadeCappa/notes/internal/auth"
)

// Error is an error that carries the status code and the message the caller
// should see. Anything that is not an Error becomes a 500 with its detail
// logged rather than returned, so internal failures can't leak through the API.
type Error struct {
	Status  int
	Message string
	// Hint is optional guidance aimed at an agent that got this wrong, e.g.
	// which values are valid. Agents recover from a specific hint; they retry
	// blindly against a bare "invalid request".
	Hint string
	err  error
}

func (e *Error) Error() string {
	if e.err != nil {
		return fmt.Sprintf("%s: %v", e.Message, e.err)
	}
	return e.Message
}

func (e *Error) Unwrap() error { return e.err }

func (e *Error) WithHint(format string, args ...any) *Error {
	e.Hint = fmt.Sprintf(format, args...)
	return e
}

func BadRequest(format string, args ...any) *Error {
	return &Error{Status: http.StatusBadRequest, Message: fmt.Sprintf(format, args...)}
}

func NotFound(format string, args ...any) *Error {
	return &Error{Status: http.StatusNotFound, Message: fmt.Sprintf(format, args...)}
}

func Conflict(format string, args ...any) *Error {
	return &Error{Status: http.StatusConflict, Message: fmt.Sprintf(format, args...)}
}

type errorBody struct {
	Error string `json:"error"`
	Hint  string `json:"hint,omitempty"`
}

func WriteJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if body == nil {
		return
	}
	if err := json.NewEncoder(w).Encode(body); err != nil {
		// The status line is already out, so this can only be logged.
		log.Printf("encoding response body: %v", err)
	}
}

// Fail writes err as JSON. Non-Error values are reported as a generic 500 and
// logged in full.
func Fail(w http.ResponseWriter, r *http.Request, err error) {
	var apiErr *Error
	if errors.As(err, &apiErr) {
		if apiErr.Status >= http.StatusInternalServerError {
			log.Printf("%s %s: %v", r.Method, r.URL.Path, err)
		}
		WriteJSON(w, apiErr.Status, errorBody{Error: apiErr.Message, Hint: apiErr.Hint})
		return
	}
	log.Printf("%s %s: %v", r.Method, r.URL.Path, err)
	WriteJSON(w, http.StatusInternalServerError, errorBody{Error: "internal error"})
}

// DecodeJSON reads a JSON body into dst, rejecting unknown fields so that a
// caller misspelling a field is told about it instead of having it silently
// dropped.
func DecodeJSON(r *http.Request, dst any) error {
	decoder := json.NewDecoder(http.MaxBytesReader(nil, r.Body, maxBodyBytes))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dst); err != nil {
		return BadRequest("malformed request body: %v", err)
	}
	return nil
}

const maxBodyBytes = 4 << 20 // 4MiB; a single note should never approach this

// PathId reads a uint64 path parameter, e.g. the {id} in /v1/notes/{id}.
func PathId(r *http.Request, name string) (uint64, error) {
	raw := r.PathValue(name)
	id, err := strconv.ParseUint(raw, 10, 64)
	if err != nil {
		return 0, BadRequest("%s must be a positive integer, got %q", name, raw)
	}
	return id, nil
}

// QueryInt reads an optional integer query parameter, clamped to [min, max].
func QueryInt(r *http.Request, name string, fallback, min, max int) (int, error) {
	raw := r.URL.Query().Get(name)
	if raw == "" {
		return fallback, nil
	}
	value, err := strconv.Atoi(raw)
	if err != nil {
		return 0, BadRequest("%s must be an integer, got %q", name, raw)
	}
	if value < min || value > max {
		return 0, BadRequest("%s must be between %d and %d, got %d", name, min, max, value)
	}
	return value, nil
}

func QueryBool(r *http.Request, name string) (bool, error) {
	raw := r.URL.Query().Get(name)
	if raw == "" {
		return false, nil
	}
	value, err := strconv.ParseBool(raw)
	if err != nil {
		return false, BadRequest("%s must be true or false, got %q", name, raw)
	}
	return value, nil
}

// Authenticator resolves an Authorization header to a user. It is an interface
// so this package need not know that identity comes from a gRPC service.
type Authenticator interface {
	GetUserId(ctx context.Context, header string) (auth.UserId, error)
}

// RequireUser resolves the caller once and stores the result in the request
// context for the handlers to read, so every route is scoped to a tenant
// without each handler repeating the lookup.
func RequireUser(authenticator Authenticator, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		userId, err := authenticator.GetUserId(r.Context(), r.Header.Get("Authorization"))
		if err != nil {
			// An outage upstream is not the caller's fault and must not look
			// like a rejected token, or a client will throw away a token that
			// was never actually checked.
			if errors.Is(err, auth.ErrUnavailable) {
				log.Printf("%s %s: resolving caller: %v", r.Method, r.URL.Path, err)
				WriteJSON(w, http.StatusServiceUnavailable, errorBody{
					Error: "identity service unavailable",
					Hint:  "the token was not checked; retry shortly",
				})
				return
			}
			w.Header().Set("WWW-Authenticate", `Bearer realm="notes"`)
			WriteJSON(w, http.StatusUnauthorized, errorBody{
				Error: "missing or invalid token",
				Hint:  "send Authorization: <authmaster token>; log in again if it has expired",
			})
			return
		}
		next.ServeHTTP(w, r.WithContext(auth.NewContext(r.Context(), userId)))
	})
}

// UserId reads the caller RequireUser resolved. It errors rather than defaulting
// so that a route accidentally mounted outside the middleware fails loudly
// instead of reading some other tenant's notes.
func UserId(r *http.Request) (auth.UserId, error) {
	userId, ok := auth.FromContext(r.Context())
	if !ok {
		return 0, fmt.Errorf("no caller in request context; this route is not behind RequireUser")
	}
	return userId, nil
}

// RequireOperatorToken gates the routes that act on the whole store rather than
// on one tenant's notes. It is a static shared secret on purpose: it names
// whoever runs the service, which is not a user authmaster knows about.
func RequireOperatorToken(token string, next http.Handler) http.Handler {
	expected := []byte(token)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Both spellings are accepted for the same reason the user routes
		// accept both: callers of a REST API reach for `Bearer` by habit.
		presented := []byte(auth.TrimBearer(r.Header.Get("Authorization")))
		if subtle.ConstantTimeCompare(presented, expected) != 1 {
			w.Header().Set("WWW-Authenticate", `Bearer realm="notes-operator"`)
			WriteJSON(w, http.StatusUnauthorized, errorBody{
				Error: "missing or invalid operator token",
				Hint:  "this route is operator-only; a user token cannot reach it",
			})
			return
		}
		next.ServeHTTP(w, r)
	})
}

type statusRecorder struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
}

func (s *statusRecorder) WriteHeader(status int) {
	if !s.wroteHeader && (status < 100 || status >= 200 || status == http.StatusSwitchingProtocols) {
		s.status = status
		s.wroteHeader = true
	}
	s.ResponseWriter.WriteHeader(status)
}

func (s *statusRecorder) Write(p []byte) (int, error) {
	s.wroteHeader = true
	return s.ResponseWriter.Write(p)
}

func (s *statusRecorder) Unwrap() http.ResponseWriter {
	return s.ResponseWriter
}

func (s *statusRecorder) Flush() {
	_ = s.FlushError()
}

func (s *statusRecorder) FlushError() error {
	s.wroteHeader = true
	err := http.NewResponseController(s.ResponseWriter).Flush()
	if errors.Is(err, http.ErrNotSupported) {
		return nil
	}
	return err
}

func LogRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started := time.Now()
		recorder := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(recorder, r)
		log.Printf("%s %s %d %s", r.Method, r.URL.Path, recorder.status, time.Since(started).Round(time.Millisecond))
	})
}
