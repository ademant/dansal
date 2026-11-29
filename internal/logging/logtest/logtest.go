// Package logtest records what the logging package writes, for tests that
// assert a line was (or wasn't) logged at a given level.
//
// It swaps slog's default logger, which is process-global, so tests using it
// must not run in parallel with other tests that log.
package logtest

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"
)

// Record is one logged line.
type Record struct {
	Level   slog.Level
	Message string
}

// Recorder collects records at every level, Debug included.
type Recorder struct {
	mu      sync.Mutex
	records []Record
}

// Capture installs a Recorder as slog's default logger until the test ends.
func Capture(t testing.TB) *Recorder {
	t.Helper()
	rec := &Recorder{}
	prev := slog.Default()
	slog.SetDefault(slog.New(&recordHandler{rec: rec}))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return rec
}

// Records returns a copy of everything logged so far.
func (r *Recorder) Records() []Record {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]Record(nil), r.records...)
}

// At returns the messages logged at exactly level.
func (r *Recorder) At(level slog.Level) []string {
	var out []string
	for _, rec := range r.Records() {
		if rec.Level == level {
			out = append(out, rec.Message)
		}
	}
	return out
}

// Containing returns the records whose message contains substr.
func (r *Recorder) Containing(substr string) []Record {
	var out []Record
	for _, rec := range r.Records() {
		if strings.Contains(rec.Message, substr) {
			out = append(out, rec)
		}
	}
	return out
}

type recordHandler struct{ rec *Recorder }

func (h *recordHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h *recordHandler) Handle(_ context.Context, r slog.Record) error {
	h.rec.mu.Lock()
	h.rec.records = append(h.rec.records, Record{Level: r.Level, Message: r.Message})
	h.rec.mu.Unlock()
	return nil
}

func (h *recordHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *recordHandler) WithGroup(string) slog.Handler      { return h }
