// Package service installs the overseer daemon as a user service of the
// platform's service manager, so it starts at login and is brought back when
// it exits unexpectedly. On macOS the service manager is launchd and the
// service is a LaunchAgent in the user's domain. Other platforms are not
// supported yet; their functions return ErrUnsupported.
package service

import (
	"errors"
	"os"
)

// Label identifies the service to the service manager. It is the same string
// as the bundle identifier of Overseer.app so that everything macOS shows the
// user about overseer carries one name.
const Label = "dev.olrik.overseer"

// EnvVar is set in the daemon's environment by the service definition. The
// daemon uses it to learn that the service manager owns its lifecycle: a
// reload then means "exit and let the manager start the replacement" rather
// than "exit and let the client start it".
const EnvVar = "OVERSEER_SERVICE"

// ErrUnsupported is returned on platforms without a service implementation.
var ErrUnsupported = errors.New("running overseer as a service is not supported on this platform")

// State describes what the service manager knows about the daemon.
type State struct {
	// Installed is true when the service definition exists on disk.
	Installed bool
	// Loaded is true when the service manager knows the job.
	Loaded bool
	// Running is true when the service manager reports a live daemon.
	Running bool
	// PID of the daemon when Running.
	PID int
	// Program the service manager runs.
	Program string
	// LastExitCode is the daemon's most recent exit status as seen by the
	// service manager.
	LastExitCode int
}

// Managed reports whether the current process was started by the service
// manager, as opposed to by a user or by another overseer process.
func Managed() bool {
	return os.Getenv(EnvVar) != ""
}
