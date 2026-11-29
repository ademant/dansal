package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/ademant/dansal/internal/logging/logtest"
)

var errorIDInBody = regexp.MustCompile(`\(error_id: ([^)]+)\)`)

// #1916: the cause is logged with the error_id; the client sees only the
// public message.
func TestLogHTTPErrorLogsCauseNotToClient(t *testing.T) {
	rec := logtest.Capture(t)
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/city/testville", nil)

	logHTTPError(rr, req, errors.New("api: 500 Internal Server Error"), "could not load city events", http.StatusBadGateway)

	if rr.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", rr.Code)
	}
	body := rr.Body.String()
	if strings.Contains(body, "api: 500") {
		t.Errorf("cause leaked to the client: %q", body)
	}
	if !strings.HasPrefix(body, "could not load city events (error_id: ") {
		t.Errorf("body = %q, want the public message plus error_id", body)
	}
	m := errorIDInBody.FindStringSubmatch(body)
	if m == nil {
		t.Fatalf("no error_id in body %q", body)
	}

	errs := rec.At(slog.LevelError)
	if len(errs) != 1 {
		t.Fatalf("want 1 Error line, got %q", errs)
	}
	for _, want := range []string{"error_id=" + m[1], "status=502", "path=/city/testville",
		"could not load city events", "cause=api: 500 Internal Server Error"} {
		if !strings.Contains(errs[0], want) {
			t.Errorf("log line missing %q: %s", want, errs[0])
		}
	}
}

func TestLogHTTPErrorNilCause(t *testing.T) {
	rec := logtest.Capture(t)
	logHTTPError(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/x", nil), nil, "not here", http.StatusBadGateway)
	errs := rec.At(slog.LevelError)
	if len(errs) != 1 || strings.Contains(errs[0], "cause=") {
		t.Fatalf("want 1 Error line without cause=, got %q", errs)
	}
}

// #1715: a client-cancelled request stays at Debug, cause included.
func TestLogHTTPErrorCancelledIsDebug(t *testing.T) {
	rec := logtest.Capture(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req := httptest.NewRequest(http.MethodGet, "/x", nil).WithContext(ctx)
	logHTTPError(httptest.NewRecorder(), req, context.Canceled, "could not load events", http.StatusBadGateway)
	if errs := rec.At(slog.LevelError); len(errs) != 0 {
		t.Fatalf("cancelled request logged at Error: %q", errs)
	}
	dbg := rec.At(slog.LevelDebug)
	if len(dbg) != 1 || !strings.Contains(dbg[0], "cause=context canceled") {
		t.Fatalf("want 1 Debug line with the cause, got %q", dbg)
	}
}

// #1919: same generator as the API: 8 lowercase base32 chars.
func TestNewErrorIDFormat(t *testing.T) {
	valid := regexp.MustCompile(`^[a-z2-7]{8}$`)
	for range 200 {
		if id := newErrorID(); !valid.MatchString(id) {
			t.Fatalf("error id %q is not 8 lowercase base32 chars", id)
		}
	}
}
