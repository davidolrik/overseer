package service

import (
	"strings"
	"testing"
)

func TestRenderPlist_DescribesTheDaemonJob(t *testing.T) {
	plist, err := renderPlist("/Applications/Overseer.app/Contents/MacOS/overseer", "/Users/me/Library/Logs/overseer.log", "/opt/homebrew/bin:/usr/bin:/bin")
	if err != nil {
		t.Fatalf("renderPlist: %v", err)
	}
	got := string(plist)

	for _, want := range []string{
		"<key>Label</key>\n\t<string>" + Label + "</string>",
		"<string>/Applications/Overseer.app/Contents/MacOS/overseer</string>\n\t\t<string>daemon</string>",
		"<key>" + EnvVar + "</key>\n\t\t<string>launchd</string>",
		"<key>PATH</key>\n\t\t<string>/opt/homebrew/bin:/usr/bin:/bin</string>",
		"<key>RunAtLoad</key>\n\t<true/>",
		"<key>SuccessfulExit</key>\n\t\t<false/>",
		"<key>StandardErrorPath</key>\n\t<string>/Users/me/Library/Logs/overseer.log</string>",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("plist is missing %q:\n%s", want, got)
		}
	}
}

func TestRenderPlist_EscapesPathsForXML(t *testing.T) {
	plist, err := renderPlist("/Volumes/Tools & Toys/<overseer>", "/tmp/a&b.log", "")
	if err != nil {
		t.Fatalf("renderPlist: %v", err)
	}
	got := string(plist)
	if strings.Contains(got, "<key>PATH</key>") {
		t.Errorf("an empty PATH must not be written into the plist:\n%s", got)
	}
	if !strings.Contains(got, "/Volumes/Tools &amp; Toys/&lt;overseer&gt;") {
		t.Errorf("program path was not escaped:\n%s", got)
	}
	if !strings.Contains(got, "/tmp/a&amp;b.log") {
		t.Errorf("log path was not escaped:\n%s", got)
	}
	if strings.Contains(got, "Tools & Toys") {
		t.Errorf("raw ampersand survived in plist:\n%s", got)
	}
}

const launchctlPrintRunning = `gui/501/dev.olrik.overseer = {
	active count = 1
	path = /Users/me/Library/LaunchAgents/dev.olrik.overseer.plist
	type = LaunchAgent
	state = running

	program = /Applications/Overseer.app/Contents/MacOS/overseer
	arguments = {
		/Applications/Overseer.app/Contents/MacOS/overseer
		daemon
	}

	pid = 4242
	last exit code = 75
	runs = 3

	event triggers = {
		dev.olrik.overseer.launchd => {
			state = active
		}
	}
	endpoints = {
		"dev.olrik.overseer" = {
			state = active
		}
	}
}
`

func TestParseLaunchctlPrint_NeverExited(t *testing.T) {
	st := parseLaunchctlPrint("gui/501/dev.olrik.overseer = {\n\tstate = running\n\tpid = 7\n\tlast exit code = (never exited)\n}\n")
	if !st.Running || st.PID != 7 || st.LastExitCode != 0 {
		t.Errorf("State = %+v", st)
	}
}

func TestParseLaunchctlPrint_RunningJob(t *testing.T) {
	st := parseLaunchctlPrint(launchctlPrintRunning)
	if !st.Loaded {
		t.Error("expected Loaded")
	}
	if !st.Running {
		t.Error("expected Running")
	}
	if st.PID != 4242 {
		t.Errorf("PID = %d, want 4242", st.PID)
	}
	if st.Program != "/Applications/Overseer.app/Contents/MacOS/overseer" {
		t.Errorf("Program = %q", st.Program)
	}
	if st.LastExitCode != 75 {
		t.Errorf("LastExitCode = %d, want 75", st.LastExitCode)
	}
}

func TestParseLaunchctlPrint_LoadedButNotRunning(t *testing.T) {
	st := parseLaunchctlPrint("gui/501/dev.olrik.overseer = {\n\tstate = not running\n\tprogram = /x/overseer\n\tlast exit code = 0\n}\n")
	if !st.Loaded {
		t.Error("expected Loaded")
	}
	if st.Running {
		t.Error("expected not Running")
	}
	if st.PID != 0 {
		t.Errorf("PID = %d, want 0", st.PID)
	}
}

// launchd names well-known exit codes after the number ("75: EX_TEMPFAIL");
// the number is what callers compare against.
func TestParseLaunchctlPrint_NamedExitCode(t *testing.T) {
	st := parseLaunchctlPrint("gui/501/dev.olrik.overseer = {\n\tstate = not running\n\tprogram = /x/overseer\n\tlast exit code = 75: EX_TEMPFAIL\n}\n")
	if st.LastExitCode != 75 {
		t.Errorf("LastExitCode = %d, want 75", st.LastExitCode)
	}
}
