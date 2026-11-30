package service

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// These indirections exist so the tests can run against a scratch home and a
// scripted launchctl instead of the real launchd.
var (
	homeDir      = os.UserHomeDir
	currentUID   = os.Getuid
	runLaunchctl = func(args ...string) (string, error) {
		out, err := exec.Command("/bin/launchctl", args...).CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}
)

// domain is the launchd domain of the logged-in user's session.
func domain() string {
	return fmt.Sprintf("gui/%d", currentUID())
}

// target names the job inside its domain, as launchctl wants it.
func target() string {
	return domain() + "/" + Label
}

func plistPath() (string, error) {
	home, err := homeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, "Library", "LaunchAgents", Label+".plist"), nil
}

func logPath() (string, error) {
	home, err := homeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, "Library", "Logs", "overseer.log"), nil
}

// Install writes the LaunchAgent that runs program as the daemon and hands it
// to launchd, which starts the daemon right away and again at every login.
// Installing over an existing service replaces it.
func Install(program string) error {
	path, err := plistPath()
	if err != nil {
		return err
	}
	logFile, err := logPath()
	if err != nil {
		return err
	}
	plist, err := renderPlist(program, logFile, os.Getenv("PATH"))
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(path, plist, 0o644); err != nil {
		return err
	}

	// A loaded job keeps running its old definition until it is booted out,
	// so a reinstall has to boot it out first. The error for a job that was
	// never loaded is the expected case and is ignored.
	runLaunchctl("bootout", target())
	// bootout returns before the old daemon has finished exiting, and a
	// bootstrap while the label still exists fails with an I/O error, so
	// wait until launchd no longer knows the job.
	waitForBootout()
	// A job the user disabled earlier (launchctl disable, or the toggle in
	// System Settings) stays disabled across bootstraps unless enabled again.
	runLaunchctl("enable", target())
	var out string
	for attempt := 0; attempt < bootstrapAttempts; attempt++ {
		if attempt > 0 {
			time.Sleep(bootoutPoll * 10)
		}
		var err error
		if out, err = runLaunchctl("bootstrap", domain(), path); err == nil {
			return nil
		}
	}
	return fmt.Errorf("launchctl bootstrap failed: %s", out)
}

// bootoutPoll is the interval between checks for a booted-out job, and
// bootstrapAttempts how often a rejected bootstrap is retried. Variables so
// tests can run them quickly.
var (
	bootoutPoll       = 100 * time.Millisecond
	bootstrapAttempts = 5
)

// waitForBootout returns once launchctl no longer finds the job, or after a
// bounded wait.
func waitForBootout() {
	for range 50 {
		if _, err := runLaunchctl("print", target()); err != nil {
			return
		}
		time.Sleep(bootoutPoll)
	}
}

// Uninstall stops the daemon, removes the job from launchd and deletes the
// LaunchAgent. It succeeds when there is nothing to remove.
func Uninstall() error {
	path, err := plistPath()
	if err != nil {
		return err
	}
	runLaunchctl("bootout", target())
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// Start asks launchd to run the daemon now. A daemon that is already running
// is left alone.
func Start() error {
	out, err := runLaunchctl("kickstart", target())
	if err != nil && !strings.Contains(out, "already") {
		return fmt.Errorf("launchctl kickstart failed: %w: %s", err, out)
	}
	return nil
}

// Status reports whether the service is installed, loaded and running.
func Status() (State, error) {
	var st State
	path, err := plistPath()
	if err != nil {
		return st, err
	}
	if _, err := os.Stat(path); err == nil {
		st.Installed = true
	}
	out, err := runLaunchctl("print", target())
	if err != nil {
		// launchctl print fails for a job that is not loaded; that is a
		// state, not an error.
		return st, nil
	}
	parsed := parseLaunchctlPrint(out)
	parsed.Installed = st.Installed
	return parsed, nil
}
