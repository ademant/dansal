package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/ademant/dansal/internal/logging/logtest"
)

func serveThroughErrorID(t *testing.T, h http.HandlerFunc) *httptest.ResponseRecorder {
	t.Helper()
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/things", nil)
	ErrorIDMiddleware(h).ServeHTTP(rr, req)
	return rr
}

// #1917: a 500 from writeInternalError is logged once, on the error_id line,
// with the cause — not a second uncorrelated "internal error:" line.
func TestWriteInternalErrorLogsOnceWithCause(t *testing.T) {
	rec := logtest.Capture(t)
	rr := serveThroughErrorID(t, func(w http.ResponseWriter, r *http.Request) {
		writeInternalError(w, errors.New("boom: disk I/O error"))
	})

	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rr.Code)
	}
	var body map[string]string
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatalf("body is not JSON: %v (%s)", err, rr.Body.String())
	}
	if body["error"] != "Internal server error" {
		t.Errorf("error = %q, want the generic message", body["error"])
	}
	if strings.Contains(rr.Body.String(), "boom") {
		t.Errorf("cause leaked to the client: %s", rr.Body.String())
	}
	if body["error_id"] == "" {
		t.Fatalf("no error_id in body: %s", rr.Body.String())
	}

	errs := rec.At(slog.LevelError)
	if len(errs) != 1 {
		t.Fatalf("want exactly 1 Error line, got %d: %q", len(errs), errs)
	}
	line := errs[0]
	for _, want := range []string{
		"error_id=" + body["error_id"], "status=500", "method=GET",
		"path=/api/v1/things", "cause=boom: disk I/O error",
	} {
		if !strings.Contains(line, want) {
			t.Errorf("log line missing %q: %s", want, line)
		}
	}
}

// The errorIDWriter is found through wrappers that implement Unwrap.
func TestWriteInternalErrorFindsWriterThroughWrappers(t *testing.T) {
	rec := logtest.Capture(t)
	serveThroughErrorID(t, func(w http.ResponseWriter, r *http.Request) {
		wrapped := &deprecationWriter{ResponseWriter: w}
		writeInternalError(wrapped, errors.New("wrapped-cause"))
	})
	errs := rec.At(slog.LevelError)
	if len(errs) != 1 || !strings.Contains(errs[0], "cause=wrapped-cause") {
		t.Fatalf("want 1 Error line with the cause, got %q", errs)
	}
}

// The first cause wins: it says why the request failed.
func TestErrorCauseFirstWins(t *testing.T) {
	rec := logtest.Capture(t)
	serveThroughErrorID(t, func(w http.ResponseWriter, r *http.Request) {
		setErrorCause(w, errors.New("first"))
		writeInternalError(w, errors.New("second"))
	})
	errs := rec.At(slog.LevelError)
	if len(errs) != 1 || !strings.Contains(errs[0], "cause=first") || strings.Contains(errs[0], "second") {
		t.Fatalf("want the first cause only, got %q", errs)
	}
}

// writeError stays a single line without a cause.
func TestWriteErrorSingleLineNoCause(t *testing.T) {
	rec := logtest.Capture(t)
	serveThroughErrorID(t, func(w http.ResponseWriter, r *http.Request) {
		writeError(w, "upstream unavailable", http.StatusBadGateway)
	})
	errs := rec.At(slog.LevelError)
	if len(errs) != 1 {
		t.Fatalf("want 1 Error line, got %q", errs)
	}
	if strings.Contains(errs[0], "cause=") {
		t.Errorf("unexpected cause on writeError line: %s", errs[0])
	}
	if !strings.Contains(errs[0], `msg="upstream unavailable"`) {
		t.Errorf("msg missing: %s", errs[0])
	}
}

// Outside ErrorIDMiddleware nothing would log the 500, so writeInternalError
// logs the cause itself.
func TestWriteInternalErrorWithoutMiddlewareStillLogs(t *testing.T) {
	rec := logtest.Capture(t)
	writeInternalError(httptest.NewRecorder(), errors.New("direct"))
	errs := rec.At(slog.LevelError)
	if len(errs) != 1 || !strings.Contains(errs[0], "direct") {
		t.Fatalf("want the fallback log line, got %q", errs)
	}
}

// #1919: error IDs come from crypto/rand.Text: 8 lowercase base32 chars.
func TestNewErrorIDFormatUnique(t *testing.T) {
	valid := regexp.MustCompile(`^[a-z2-7]{8}$`)
	seen := map[string]bool{}
	for range 1000 {
		id := newErrorID()
		if !valid.MatchString(id) {
			t.Fatalf("error id %q is not 8 lowercase base32 chars", id)
		}
		if seen[id] {
			t.Fatalf("duplicate error id %q in 1000", id)
		}
		seen[id] = true
	}
}

// #1919: a request the client cancelled logs at Debug, not Error, even as a
// 500 — mirroring the web side's #1715 downgrade. The cause is kept.
func TestErrorIDMiddlewareCancelledIsDebug(t *testing.T) {
	rec := logtest.Capture(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/things", nil).WithContext(ctx)
	ErrorIDMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeInternalError(w, context.Canceled)
	})).ServeHTTP(httptest.NewRecorder(), req)

	if errs := rec.At(slog.LevelError); len(errs) != 0 {
		t.Fatalf("cancelled request logged at Error: %q", errs)
	}
	dbg := rec.At(slog.LevelDebug)
	if len(dbg) != 1 || !strings.Contains(dbg[0], "status=500") || !strings.Contains(dbg[0], "cause=context canceled") {
		t.Fatalf("want 1 Debug line with status and cause, got %q", dbg)
	}
}
