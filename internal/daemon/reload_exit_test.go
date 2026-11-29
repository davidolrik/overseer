package daemon

import "testing"

func TestReloadExitCode_UnderServiceManagerAsksForRestart(t *testing.T) {
	if got := reloadExitCode(true); got == 0 {
		t.Error("a managed daemon must exit non-zero on reload so launchd restarts it")
	}
}

func TestReloadExitCode_StandaloneExitsCleanly(t *testing.T) {
	if got := reloadExitCode(false); got != 0 {
		t.Errorf("reloadExitCode(false) = %d, want 0 (the client starts the replacement)", got)
	}
}
