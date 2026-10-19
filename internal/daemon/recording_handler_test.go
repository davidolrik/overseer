package daemon

import (
	"context"
	"log/slog"
	"sync"
	"testing"
)

// recordedLog is one record captured by recordingHandler.
type recordedLog struct {
	Level   slog.Level
	Message string
}

// recordingHandler is a slog.Handler that keeps every record it is given so a
// test can assert on the level a message was logged at.
type recordingHandler struct {
	mu      sync.Mutex
	records []recordedLog
}

func (h *recordingHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h *recordingHandler) Handle(_ context.Context, r slog.Record) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.records = append(h.records, recordedLog{Level: r.Level, Message: r.Message})
	return nil
}

func (h *recordingHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *recordingHandler) WithGroup(string) slog.Handler      { return h }

func (h *recordingHandler) Records() []recordedLog {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]recordedLog(nil), h.records...)
}

// recordLogs installs a recordingHandler as the default logger for the test.
func recordLogs(t *testing.T) *recordingHandler {
	t.Helper()
	h := &recordingHandler{}
	old := slog.Default()
	slog.SetDefault(slog.New(h))
	t.Cleanup(func() { slog.SetDefault(old) })
	return h
}
