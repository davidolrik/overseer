package service

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// ProgramLink is the path the service manager runs the daemon through: a
// symlink in overseer's config directory that overseer keeps pointed at the
// executable the daemon was last started from. The service definition never
// changes, so an upgrade needs no re-registration; the next start simply
// follows the link. This is what keeps the service alive across installs
// whose paths change from version to version, such as mise's.
func ProgramLink(configDir string) string {
	return filepath.Join(configDir, "bin", "overseer")
}

// PointProgramLink makes link refer to target. The link is replaced
// atomically, so a daemon start that races with the update sees either the
// old target or the new one, never a missing link.
func PointProgramLink(link, target string) error {
	if !filepath.IsAbs(target) {
		return fmt.Errorf("program link target must be absolute, got %q", target)
	}
	if filepath.Clean(target) == filepath.Clean(link) {
		return errors.New("program link cannot point at itself")
	}
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		return err
	}
	tmp := link + ".new"
	os.Remove(tmp)
	if err := os.Symlink(target, tmp); err != nil {
		return err
	}
	if err := os.Rename(tmp, link); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

// InvokedExecutable returns the absolute path this process was started
// through, with symlinks left unresolved. A path like Homebrew's bin link or
// mise's shim is the stable name for "the overseer on my PATH", which is what
// the program link should follow; resolving it would pin a versioned target.
func InvokedExecutable() (string, error) {
	program := os.Args[0]
	if !strings.ContainsRune(program, os.PathSeparator) {
		found, err := exec.LookPath(program)
		if err != nil {
			return "", err
		}
		program = found
	}
	return filepath.Abs(program)
}
