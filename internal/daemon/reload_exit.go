package daemon

// exitCodeReload is the status a service-managed daemon exits with after a
// RELOAD. The service definition restarts the daemon only on a non-zero exit,
// so this is what asks the service manager for the replacement. The value is
// EX_TEMPFAIL from sysexits(3): the condition is temporary and a retry is the
// right response.
const exitCodeReload = 75

// reloadExitCode chooses the exit status for a RELOAD. Under a service manager
// the manager starts the replacement daemon and must be told to; started by
// hand, the client that sent RELOAD starts the replacement and a clean exit is
// what it expects.
func reloadExitCode(managed bool) int {
	if managed {
		return exitCodeReload
	}
	return 0
}
