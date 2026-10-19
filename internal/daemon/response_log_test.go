package daemon

import (
	"log/slog"
	"testing"
)

func TestLogMessages_StatusMapsToLevel(t *testing.T) {
	h := recordLogs(t)

	var resp Response
	resp.AddMessage("plain", "INFO")
	resp.AddMessage("careful", "WARN")
	resp.AddMessage("broken", "ERROR")
	resp.AddMessage("[vpn] Password:", "DEBUG")
	resp.LogMessages()

	want := []recordedLog{
		{slog.LevelInfo, "plain"},
		{slog.LevelWarn, "careful"},
		{slog.LevelError, "broken"},
		{slog.LevelDebug, "[vpn] Password:"},
	}
	got := h.Records()
	if len(got) != len(want) {
		t.Fatalf("expected %d records, got %d: %+v", len(want), len(got), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("record %d: expected %+v, got %+v", i, want[i], got[i])
		}
	}
}
