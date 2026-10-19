package daemon

import "testing"

func TestCompanionOutputText_ScriptOutput(t *testing.T) {
	text, ok := companionOutputText("2026-10-19 08:34:23 [output] No accounts configured for use with 1Password CLI.\r\n")
	if !ok {
		t.Fatal("expected script output to be forwarded")
	}
	if text != "No accounts configured for use with 1Password CLI." {
		t.Errorf("expected bare text without timestamp, tag or line ending, got %q", text)
	}
}

func TestCompanionOutputText_DaemonNotesAreNotForwarded(t *testing.T) {
	if _, ok := companionOutputText(formatDaemonMessage("Restarting companion '%s'...\n", "vpn")); ok {
		t.Error("daemon-side notes are already reported as progress and must not be forwarded again")
	}
}

func TestCompanionProgressStatus(t *testing.T) {
	cases := []struct {
		name string
		p    CompanionProgress
		want string
	}{
		{"progress", CompanionProgress{Name: "vpn", Message: "Starting companion 'vpn'..."}, "INFO"},
		{"error", CompanionProgress{Name: "vpn", Message: "Companion 'vpn' failed", IsError: true}, "WARN"},
		{"output", CompanionProgress{Name: "vpn", Message: "[vpn] Password:", IsOutput: true}, "DEBUG"},
	}
	for _, c := range cases {
		if got := companionProgressStatus(c.p); got != c.want {
			t.Errorf("%s: expected %s, got %s", c.name, c.want, got)
		}
	}
}
