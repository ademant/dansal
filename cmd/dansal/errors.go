package main

import (
	"bytes"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"

	"github.com/ademant/dansal/internal/logging"
)

// writeError answers with a JSON error. Server errors are logged once by
// ErrorIDMiddleware (#1646), so this does not log them again.
func writeError(w http.ResponseWriter, msg string, code int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

// writeErrorCode is writeError plus a stable machine-readable "error_code",
// for the handful of error conditions a client needs to react to
// specifically rather than just display (#1376) — e.g. dansal_web mapping a
// jsonld suggestion's "no machine-readable events" to a translated i18n
// string instead of passing the English msg straight through to an
// anonymous, potentially non-English-speaking submitter. The existing
// error_id (errorIDWriter.flush, below) is a random per-request support
// token, not a machine code, so it cannot be reused for this — the two
// fields coexist in the same JSON body without conflict.
func writeErrorCode(w http.ResponseWriter, code string, msg string, status int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]string{"error": msg, "error_code": code})
}

// Field error codes (#2215, #2217): what is wrong with the named field.
const (
	fieldRequired  = "required"
	fieldInvalid   = "invalid"
	fieldDuplicate = "duplicate"
	fieldReserved  = "reserved"
)

// fieldError is a refusal that concerns one request field. Code paths shared
// with imports return it as an error; handlers answer it with
// writeFieldError. Error() keeps the "field: message" text logs already show.
type fieldError struct {
	Field, Code, Msg string
}

func (e *fieldError) Error() string { return e.Field + ": " + e.Msg }

// writeFieldError answers a refusal naming the field (its API property name)
// next to "error" and "error_code", so a form can mark the input (#2215).
func writeFieldError(w http.ResponseWriter, field, code, msg string, status int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]string{"error": msg, "error_code": code, "field": field})
}

// writeFieldErr answers a *fieldError with 400 and reports true; any other
// error is left to the caller.
func writeFieldErr(w http.ResponseWriter, err error) bool {
	var fe *fieldError
	if !errors.As(err, &fe) {
		return false
	}
	writeFieldError(w, fe.Field, fe.Code, fe.Msg, http.StatusBadRequest)
	return true
}

// httpRefusal is an error that carries its own answer: status and JSON body
// (#2418). Helpers that refuse with different statuses return one; the
// handler writes it with writeRefusal.
type httpRefusal struct {
	Status int
	Body   any
}

// refusal is the plain {"error": msg} answer with status.
func refusal(status int, msg string) *httpRefusal {
	return &httpRefusal{Status: status, Body: map[string]string{"error": msg}}
}

func (e *httpRefusal) Error() string { return fmt.Sprintf("HTTP %d: %v", e.Status, e.Body) }

// writeRefusal answers err: an *httpRefusal with its own status and body, a
// *fieldError with 400 naming the field, anything else as an internal error.
func writeRefusal(w http.ResponseWriter, err error) {
	var hr *httpRefusal
	if errors.As(err, &hr) {
		writeJSONStatus(w, hr.Status, hr.Body)
		return
	}
	if writeFieldErr(w, err) {
		return
	}
	writeInternalError(w, err)
}

// writeBadRequest answers a validation error with 400: a *fieldError names
// the field, any other error is a plain message (#2418).
func writeBadRequest(w http.ResponseWriter, err error) {
	if !writeFieldErr(w, err) {
		writeError(w, err.Error(), http.StatusBadRequest)
	}
}

// timeFieldError is the fieldError for an empty or unreadable time value.
func timeFieldError(field, value string, err error) *fieldError {
	if strings.TrimSpace(value) == "" {
		return &fieldError{Field: field, Code: fieldRequired, Msg: field + " is required"}
	}
	return &fieldError{Field: field, Code: fieldInvalid, Msg: err.Error()}
}

// writeInternalError sends a generic 500 message to the client, preventing
// internal DB/system details from leaking. The raw error goes to the
// errorIDWriter, which logs it once as cause= on the same line as the
// error_id, method and path (#1917). Only when no errorIDWriter wraps w (a
// handler called directly, outside ErrorIDMiddleware) is it logged here, so
// the cause is never lost.
func writeInternalError(w http.ResponseWriter, err error) {
	if !setErrorCause(w, err) {
		logging.Errorf("internal error: %v", err)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusInternalServerError)
	json.NewEncoder(w).Encode(map[string]string{"error": "Internal server error"})
}

// readBodyOrError reads r.Body fully, writing a 413 with guidance to reduce
// the payload size (e.g. splitting a bulk-create array into multiple smaller
// requests) when the body exceeds config.Server.MaxBodyBytes (enforced by
// MaxBodyMiddleware's MaxBytesReader), or a plain 400 for any other read
// error. Returns ok=false after already writing the error response.
func readBodyOrError(w http.ResponseWriter, r *http.Request) (body []byte, ok bool) {
	body, err := io.ReadAll(r.Body)
	if err == nil {
		return body, true
	}
	if errors.As(err, new(*http.MaxBytesError)) {
		writeError(w, fmt.Sprintf(
			"request body exceeds the %d MB limit — reduce the payload size (e.g. split a bulk-create array into multiple smaller requests)",
			conf().Server.MaxBodyBytes>>20,
		), http.StatusRequestEntityTooLarge)
		return nil, false
	}
	writeError(w, "could not read request body", http.StatusBadRequest)
	return nil, false
}

// writeRateLimited answers a 429 with a Retry-After header (#1969) so clients
// back off for a known interval instead of guessing. retryAfterSecs is
// clamped to at least 1. Shared by every per-IP / per-account limiter.
func writeRateLimited(w http.ResponseWriter, retryAfterSecs int, msg string) {
	if retryAfterSecs < 1 {
		retryAfterSecs = 1
	}
	w.Header().Set("Retry-After", strconv.Itoa(retryAfterSecs))
	writeError(w, msg, http.StatusTooManyRequests)
}

// writeJSON sets Content-Type and encodes v as JSON with HTTP 200.
func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

// writeJSONStatus is writeJSON with an explicit non-200 status code, for the
// handful of endpoints returning 201/202 on success.
func writeJSONStatus(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

// decodeJSONBody decodes r.Body's JSON into dst, writing a uniform error
// response and returning false on failure — a 413 (via readBodyOrError's
// wording) when the body exceeds config.Server.MaxBodyBytes, a plain 400
// otherwise. Callers should `return` immediately when this returns false.
// Consolidates the ~67 hand-rolled json.NewDecoder(r.Body).Decode sites that
// previously wrote ad-hoc "invalid request body" errors and, unlike this
// helper, didn't map *http.MaxBytesError to 413 (#1011).
func decodeJSONBody(w http.ResponseWriter, r *http.Request, dst any) bool {
	if err := json.NewDecoder(r.Body).Decode(dst); err != nil {
		if errors.As(err, new(*http.MaxBytesError)) {
			writeError(w, fmt.Sprintf(
				"request body exceeds the %d MB limit — reduce the payload size (e.g. split a bulk-create array into multiple smaller requests)",
				conf().Server.MaxBodyBytes>>20,
			), http.StatusRequestEntityTooLarge)
			return false
		}
		writeError(w, "Invalid request body", http.StatusBadRequest)
		return false
	}
	return true
}

// intPathValue parses the named path value as an integer via strconv.Atoi.
// Moved here from register.go and reimplemented on Atoi instead of
// fmt.Sscan, which silently accepted "+5"/leading-whitespace/partial
// parses (#1013).
func intPathValue(r *http.Request, key string) (int, error) {
	v := r.PathValue(key)
	if v == "" {
		return 0, fmt.Errorf("missing path value %s", key)
	}
	return strconv.Atoi(v)
}

// requireIntPathValue parses the named path value as an integer, writing a
// uniform 400 with errMsg and returning ok=false on failure. Callers should
// `return` immediately when this returns false. Consolidates the ~63
// hand-rolled `id, err := intPathValue(...); if err != nil { writeError(...) }`
// sites (#1318) — errMsg is kept per-caller since messages vary ("invalid id",
// "invalid event id", "Invalid user ID", ...).
func requireIntPathValue(w http.ResponseWriter, r *http.Request, key, errMsg string) (int, bool) {
	v, err := intPathValue(r, key)
	if err != nil {
		writeError(w, errMsg, http.StatusBadRequest)
		return 0, false
	}
	return v, true
}

// rowOr404 handles the result of a single-row lookup (db.QueryRow/scanX):
// writes a 404 with msg for sql.ErrNoRows, a generic 500 (writeInternalError)
// for any other error, and returns ok=true only when err is nil. Callers
// should `return` immediately when this returns false. Consolidates the bulk
// of the ~125 hand-written `if errors.Is(err, sql.ErrNoRows) {...}; if err != nil
// {...}` pairs (#1508) — sites with extra branches (e.g. a 410 Gone check
// ahead of the plain 404) keep their own handling, since that's distinct
// tombstone semantics (#1433), not a not-found.
func rowOr404(w http.ResponseWriter, err error, msg string) bool {
	if err == nil {
		return true
	}
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, msg, http.StatusNotFound)
	} else {
		writeInternalError(w, err)
	}
	return false
}

// requireRole writes a 403 and returns false unless userRole is one of
// allowed. Consolidates the ~23 hand-rolled
// `if userRole != RoleAdmin && userRole != RoleUser { writeError(w, "Forbidden", ...) }`
// sites (#1318) — mirrors requireExistingOrgMember/requireEventOrg's
// write-and-return-bool shape.
func requireRole(w http.ResponseWriter, userRole string, allowed ...string) bool {
	if !slices.Contains(allowed, userRole) {
		writeError(w, "Forbidden", http.StatusForbidden)
		return false
	}
	return true
}

// newErrorID returns a short random ID for correlating errors across log
// entries and user-visible messages: 8 lowercase base32 characters (40
// bits) from crypto/rand.Text, which cannot fail (#1919).
func newErrorID() string {
	return strings.ToLower(rand.Text()[:8])
}

// shouldCaptureError returns true for status codes that warrant an error_id:
// anything that is not 2xx, 3xx, 401, 403, or 404.
func shouldCaptureError(code int) bool {
	if code < 400 {
		return false
	}
	return code != 401 && code != 403 && code != 404
}

// errorIDWriter buffers the response body for qualifying status codes so that
// an error_id can be injected before anything is written to the wire.
type errorIDWriter struct {
	http.ResponseWriter
	req       *http.Request
	code      int
	buf       bytes.Buffer
	capture   bool
	committed bool
	cause     error // underlying error, logged as cause= (#1917)
}

// setErrorCause records the first cause; a later one would describe a
// follow-on failure, not why the request failed.
func (e *errorIDWriter) setErrorCause(err error) {
	if e.cause == nil {
		e.cause = err
	}
}

// setErrorCause hands err to the errorIDWriter wrapping w, looking through
// any wrapper with an Unwrap method (gzip, metrics, deprecation, …). It
// reports whether one was found.
func setErrorCause(w http.ResponseWriter, err error) bool {
	for w != nil {
		if e, ok := w.(*errorIDWriter); ok {
			e.setErrorCause(err)
			return true
		}
		u, ok := w.(interface{ Unwrap() http.ResponseWriter })
		if !ok {
			return false
		}
		w = u.Unwrap()
	}
	return false
}

func (e *errorIDWriter) WriteHeader(code int) {
	e.code = code
	e.capture = shouldCaptureError(code)
	if !e.capture {
		e.committed = true
		e.ResponseWriter.WriteHeader(code)
	}
}

func (e *errorIDWriter) Write(b []byte) (int, error) {
	if e.capture {
		return e.buf.Write(b)
	}
	// If Write is called without WriteHeader (implicit 200), mark committed.
	if !e.committed {
		e.committed = true
	}
	return e.ResponseWriter.Write(b)
}

// Unwrap lets http.ResponseController (e.g. SetWriteDeadline) see through
// this wrapper to the underlying ResponseWriter, per its documented contract.
func (e *errorIDWriter) Unwrap() http.ResponseWriter { return e.ResponseWriter }

func (e *errorIDWriter) flush() {
	if !e.capture {
		return
	}

	errorID := newErrorID()

	// Inject error_id into JSON body when possible; fall back to original body.
	body := e.buf.Bytes()
	var v map[string]any
	if json.Unmarshal(bytes.TrimSpace(body), &v) == nil {
		v["error_id"] = errorID
		if modified, err := json.Marshal(v); err == nil {
			body = append(modified, '\n')
		}
	}

	// Log anonymised context (no IP, no username; user_id only when present).
	// msg mirrors what the client saw, so a user-reported error_id maps to the
	// exact error message.
	msg, _ := v["error"].(string)
	userID, _ := strconv.Atoi(e.req.Header.Get("X-User-ID"))
	line := fmt.Sprintf("error_id=%s status=%d method=%s path=%s", errorID, e.code, e.req.Method, e.req.URL.Path)
	if userID > 0 {
		line += fmt.Sprintf(" user_id=%d", userID)
	}
	line += fmt.Sprintf(" msg=%q", msg)
	// Last, since a cause can contain spaces (#1917).
	if e.cause != nil {
		line += fmt.Sprintf(" cause=%v", e.cause)
	}
	// Server errors are Error, rate limits Warn, other client errors Debug
	// (#1646). A request the client cancelled is Debug whatever its status,
	// as on the web side (#1715, #1919): the disconnect caused it.
	switch {
	case e.req.Context().Err() != nil:
		logging.Debugf("%s", line)
	case e.code >= 500:
		logging.Errorf("%s", line)
	case e.code == 429:
		logging.Warnf("%s", line)
	default:
		logging.Debugf("%s", line)
	}

	e.ResponseWriter.WriteHeader(e.code)
	e.ResponseWriter.Write(body)
}

// ErrorIDMiddleware intercepts error responses (non-2xx/3xx/401/403/404), assigns
// each a unique error_id, logs it anonymised, and injects the error_id into
// the JSON body. It must sit inside GzipMiddleware so it sees uncompressed JSON.
func ErrorIDMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		eiw := &errorIDWriter{ResponseWriter: w, req: r}
		next.ServeHTTP(eiw, r)
		eiw.flush()
	})
}

// PanicRecoveryMiddleware recovers from a panic anywhere downstream, logs the
// stack trace with the request method/path, and writes a generic JSON 500
// instead of letting net/http kill the connection with a bare stack trace
// (#991). It must sit inside ErrorIDMiddleware so the 500 still gets an
// error_id assigned and logged the same way as any other error response.
func PanicRecoveryMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				logging.Errorf("panic: %v method=%s path=%s\n%s", rec, r.Method, r.URL.Path, debug.Stack())
				writeError(w, "Internal server error", http.StatusInternalServerError)
			}
		}()
		next.ServeHTTP(w, r)
	})
}
