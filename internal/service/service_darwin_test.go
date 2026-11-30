package service

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeLaunchctl records every launchctl invocation and answers from a script
// keyed on the subcommand, so the tests never touch the real launchd.
type fakeLaunchctl struct {
	calls   [][]string
	replies map[string]struct {
		out string
		err error
	}
	// onCall, when set, sees every invocation before it is answered, so a
	// test can change the script as the sequence progresses.
	onCall func(args []string)
}

func (f *fakeLaunchctl) run(args ...string) (string, error) {
	f.calls = append(f.calls, args)
	if f.onCall != nil {
		f.onCall(args)
	}
	if r, ok := f.replies[args[0]]; ok {
		return r.out, r.err
	}
	return "", nil
}

func (f *fakeLaunchctl) subcommands() []string {
	var names []string
	for _, c := range f.calls {
		names = append(names, c[0])
	}
	return names
}

// useFakes points the package at a temporary home and a scripted launchctl.
func useFakes(t *testing.T) (home string, lc *fakeLaunchctl) {
	t.Helper()
	home = t.TempDir()
	lc = &fakeLaunchctl{replies: map[string]struct {
		out string
		err error
	}{}}

	// Unless a test says otherwise, launchd knows no job: that is what
	// `launchctl print` answers when nothing is loaded.
	lc.replies["print"] = struct {
		out string
		err error
	}{"Could not find service \"dev.olrik.overseer\" in domain for user gui: 501", errors.New("exit status 113")}

	oldHome, oldRun, oldUID, oldPoll := homeDir, runLaunchctl, currentUID, bootoutPoll
	homeDir = func() (string, error) { return home, nil }
	runLaunchctl = lc.run
	currentUID = func() int { return 501 }
	bootoutPoll = time.Millisecond
	t.Cleanup(func() { homeDir, runLaunchctl, currentUID, bootoutPoll = oldHome, oldRun, oldUID, oldPoll })
	return home, lc
}

// launchctlCommands lists the subcommands run, leaving out the `print` polls
// Install uses to wait for a booted-out job.
func (f *fakeLaunchctl) commands() []string {
	var names []string
	for _, c := range f.calls {
		if c[0] != "print" {
			names = append(names, c[0])
		}
	}
	return names
}

func TestInstall_WritesPlistAndBootstrapsTheJob(t *testing.T) {
	home, lc := useFakes(t)

	if err := Install("/Applications/Overseer.app/Contents/MacOS/overseer"); err != nil {
		t.Fatalf("Install: %v", err)
	}

	plistPath := filepath.Join(home, "Library", "LaunchAgents", Label+".plist")
	data, err := os.ReadFile(plistPath)
	if err != nil {
		t.Fatalf("plist was not written: %v", err)
	}
	if !strings.Contains(string(data), "/Applications/Overseer.app/Contents/MacOS/overseer") {
		t.Errorf("plist does not name the program:\n%s", data)
	}

	want := []string{"bootout", "enable", "bootstrap"}
	if got := lc.commands(); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("launchctl calls = %v, want %v", got, want)
	}
	last := lc.calls[len(lc.calls)-1]
	if last[1] != "gui/501" || last[2] != plistPath {
		t.Errorf("bootstrap args = %v, want gui/501 %s", last[1:], plistPath)
	}
	if lc.calls[0][1] != "gui/501/"+Label {
		t.Errorf("bootout target = %q, want gui/501/%s", lc.calls[0][1], Label)
	}
}

func TestInstall_WaitsForTheOldJobToDisappearBeforeBootstrapping(t *testing.T) {
	_, lc := useFakes(t)

	// launchctl print keeps finding the job for a while after bootout, the
	// way launchd behaves while the old daemon is still exiting.
	prints := 0
	lc.replies["print"] = struct {
		out string
		err error
	}{"", nil}
	lc.onCall = func(args []string) {
		if args[0] == "print" {
			prints++
			if prints >= 3 {
				lc.replies["print"] = struct {
					out string
					err error
				}{"Could not find service", errors.New("exit status 113")}
			}
		}
	}

	if err := Install("/x/overseer"); err != nil {
		t.Fatalf("Install: %v", err)
	}
	got := lc.subcommands()
	if got[0] != "bootout" || got[len(got)-1] != "bootstrap" {
		t.Fatalf("launchctl calls = %v, want bootout first and bootstrap last", got)
	}
	if prints < 3 {
		t.Errorf("bootstrap ran after %d print checks; it must wait until the job is gone", prints)
	}
}

func TestInstall_RetriesABootstrapThatLaunchdRejectsTransiently(t *testing.T) {
	_, lc := useFakes(t)

	attempts := 0
	lc.replies["bootstrap"] = struct {
		out string
		err error
	}{"Bootstrap failed: 5: Input/output error", errors.New("exit status 5")}
	lc.onCall = func(args []string) {
		if args[0] == "bootstrap" {
			attempts++
			if attempts == 2 {
				delete(lc.replies, "bootstrap")
			}
		}
	}

	if err := Install("/x/overseer"); err != nil {
		t.Fatalf("Install should succeed once bootstrap stops failing: %v", err)
	}
	if attempts < 2 {
		t.Errorf("bootstrap attempts = %d, want a retry", attempts)
	}
}

func TestInstall_ToleratesBootoutOfAnUnknownJob(t *testing.T) {
	_, lc := useFakes(t)
	lc.replies["bootout"] = struct {
		out string
		err error
	}{"Boot-out failed: 3: No such process", errors.New("exit status 3")}

	if err := Install("/x/overseer"); err != nil {
		t.Fatalf("Install should ignore a failed bootout of a job that is not loaded: %v", err)
	}
}

func TestInstall_ReportsBootstrapFailure(t *testing.T) {
	_, lc := useFakes(t)
	lc.replies["bootstrap"] = struct {
		out string
		err error
	}{"Bootstrap failed: 5: Input/output error", errors.New("exit status 5")}

	err := Install("/x/overseer")
	if err == nil || !strings.Contains(err.Error(), "Input/output error") {
		t.Fatalf("expected the launchctl message in the error, got %v", err)
	}
}

func TestUninstall_BootsOutAndRemovesThePlist(t *testing.T) {
	home, lc := useFakes(t)
	plistPath := filepath.Join(home, "Library", "LaunchAgents", Label+".plist")
	os.MkdirAll(filepath.Dir(plistPath), 0o755)
	os.WriteFile(plistPath, []byte("<plist/>"), 0o644)

	if err := Uninstall(); err != nil {
		t.Fatalf("Uninstall: %v", err)
	}
	if _, err := os.Stat(plistPath); !os.IsNotExist(err) {
		t.Errorf("plist still exists after Uninstall")
	}
	if got := lc.subcommands(); strings.Join(got, ",") != "bootout" {
		t.Errorf("launchctl calls = %v, want [bootout]", got)
	}
}

func TestUninstall_WhenNothingIsInstalled(t *testing.T) {
	useFakes(t)
	if err := Uninstall(); err != nil {
		t.Fatalf("Uninstall of a missing service should succeed: %v", err)
	}
}

func TestStatus_ReportsRunningJob(t *testing.T) {
	home, lc := useFakes(t)
	plistPath := filepath.Join(home, "Library", "LaunchAgents", Label+".plist")
	os.MkdirAll(filepath.Dir(plistPath), 0o755)
	os.WriteFile(plistPath, []byte("<plist/>"), 0o644)
	lc.replies["print"] = struct {
		out string
		err error
	}{launchctlPrintRunning, nil}

	st, err := Status()
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if !st.Installed || !st.Loaded || !st.Running || st.PID != 4242 {
		t.Errorf("Status = %+v", st)
	}
}

func TestStatus_WhenJobIsNotLoaded(t *testing.T) {
	_, lc := useFakes(t)
	lc.replies["print"] = struct {
		out string
		err error
	}{"Could not find service \"dev.olrik.overseer\" in domain for user gui: 501", errors.New("exit status 113")}

	st, err := Status()
	if err != nil {
		t.Fatalf("Status should not fail for an unloaded job: %v", err)
	}
	if st.Installed || st.Loaded || st.Running {
		t.Errorf("Status = %+v, want nothing installed", st)
	}
}

func TestStart_KickstartsTheJob(t *testing.T) {
	_, lc := useFakes(t)
	if err := Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if len(lc.calls) != 1 || lc.calls[0][0] != "kickstart" || lc.calls[0][len(lc.calls[0])-1] != "gui/501/"+Label {
		t.Errorf("launchctl calls = %v, want kickstart of gui/501/%s", lc.calls, Label)
	}
}

func TestManaged_FollowsTheEnvironment(t *testing.T) {
	t.Setenv(EnvVar, "")
	if Managed() {
		t.Error("Managed() should be false without the variable")
	}
	t.Setenv(EnvVar, "launchd")
	if !Managed() {
		t.Error("Managed() should be true when the service manager set the variable")
	}
}
