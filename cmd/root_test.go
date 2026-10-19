package cmd

import (
	"log/slog"
	"testing"
)

func TestLogLevelForVerbosity_DefaultIsInfo(t *testing.T) {
	if got := logLevelForVerbosity(0); got != slog.LevelInfo {
		t.Errorf("expected LevelInfo without -v, got %v", got)
	}
}

func TestLogLevelForVerbosity_AnyVerbosityIsDebug(t *testing.T) {
	for _, v := range []int{1, 2, 3} {
		if got := logLevelForVerbosity(v); got != slog.LevelDebug {
			t.Errorf("expected LevelDebug for verbosity %d, got %v", v, got)
		}
	}
}
