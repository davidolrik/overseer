package cmd

import (
	"fmt"
	"log/slog"
	"os"

	"github.com/spf13/cobra"
	"go.olrik.dev/overseer/internal/core"
	"go.olrik.dev/overseer/internal/daemon"
	"go.olrik.dev/overseer/internal/service"
)

func NewServiceCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "service",
		Short: "Run the daemon as a login service",
		Long: `Run the overseer daemon as a service of the operating system's service manager.

Once installed, the daemon starts when you log in, is restarted if it exits
unexpectedly, and survives the terminal it was started from. 'overseer start',
'stop', 'restart' and 'reload' keep working and go through the service manager.

On macOS the service is a LaunchAgent in your user session. It appears under
System Settings > General > Login Items & Extensions as "Overseer".`,
		Args: cobra.NoArgs,
	}
	cmd.AddCommand(
		newServiceInstallCommand(),
		newServiceUninstallCommand(),
		newServiceStatusCommand(),
	)
	return cmd
}

func newServiceInstallCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "install",
		Short: "Install the daemon as a login service and start it",
		Long: `Install the overseer daemon as a login service and start it.

The service runs overseer through a link that overseer keeps pointed at the
executable the daemon was last started from, so run this from the overseer
you want to keep: for a Homebrew install that is the overseer on your PATH.
Later upgrades are picked up with 'overseer reload' from the new install.

A daemon that is already running is handed over to the service without
disconnecting its tunnels.`,
		Args: cobra.NoArgs,
		Run: func(cmd *cobra.Command, args []string) {
			program, err := service.InvokedExecutable()
			if err != nil {
				slog.Error(fmt.Sprintf("Cannot determine the overseer executable: %v", err))
				os.Exit(1)
			}
			link := service.ProgramLink(core.Config.ConfigPath)
			if err := service.PointProgramLink(link, program); err != nil {
				slog.Error(fmt.Sprintf("Cannot create the service's program link: %v", err))
				os.Exit(1)
			}

			previousPID, _ := daemon.DaemonPID()
			state, _ := service.Status()
			_, running := daemon.SendCommand("STATUS")
			switch {
			case running == nil && state.Loaded:
				// Re-registering a loaded job makes launchd terminate the
				// daemon; HANDOVER makes it leave its tunnels for the daemon
				// the new registration starts.
				slog.Info("Re-registering the service (tunnels are preserved)...")
				resp, err := daemon.SendCommand("HANDOVER")
				if err != nil {
					slog.Error(fmt.Sprintf("Failed to prepare the running daemon: %v", err))
					os.Exit(1)
				}
				if len(resp.Messages) > 0 && resp.Messages[0].Status == "ERROR" {
					// A daemon from before the handover command cannot keep its
					// tunnels through re-registration; they reconnect under the
					// new daemon according to the context rules.
					slog.Warn("The running daemon predates handover support; its tunnels will be reconnected rather than preserved")
				}
			case running == nil:
				// A daemon started by hand is asked to reload: it exits and
				// leaves its tunnels running, and the daemon the service
				// starts in its place adopts them.
				slog.Info("Handing the running daemon over to the service (tunnels are preserved)...")
				if _, err := daemon.SendCommand("RELOAD"); err != nil {
					slog.Error(fmt.Sprintf("Failed to stop the running daemon: %v", err))
					os.Exit(1)
				}
				if err := daemon.WaitForDaemonStop(); err != nil {
					slog.Warn(fmt.Sprintf("Daemon stop verification failed: %v", err))
				}
			}

			if err := service.Install(link); err != nil {
				slog.Error(fmt.Sprintf("Failed to install service: %v", err))
				os.Exit(1)
			}
			if err := daemon.WaitForDaemonReplacement(previousPID); err != nil {
				slog.Error(fmt.Sprintf("Service installed, but the daemon did not start: %v", err))
				slog.Error("Run 'overseer service status' and check the service log for details")
				os.Exit(1)
			}
			slog.Info(fmt.Sprintf("Service installed; it runs %s", program))
		},
	}
}

func newServiceUninstallCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "uninstall",
		Short: "Stop the daemon and remove the login service",
		Long: `Stop the daemon and remove the login service.

Tunnels are disconnected when the service stops. Afterwards the daemon can be
started by hand again with 'overseer start'.`,
		Args: cobra.NoArgs,
		Run: func(cmd *cobra.Command, args []string) {
			if err := service.Uninstall(); err != nil {
				slog.Error(fmt.Sprintf("Failed to uninstall service: %v", err))
				os.Exit(1)
			}
			slog.Info("Service removed; use 'overseer start' to run the daemon without it")
		},
	}
}

func newServiceStatusCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Show whether the daemon runs as a login service",
		Args:  cobra.NoArgs,
		Run: func(cmd *cobra.Command, args []string) {
			st, err := service.Status()
			if err != nil {
				slog.Error(fmt.Sprintf("Failed to query the service manager: %v", err))
				os.Exit(1)
			}
			switch {
			case !st.Installed && !st.Loaded:
				slog.Info("Service is not installed; run 'overseer service install' to run the daemon as a login service")
			case st.Running:
				slog.Info(fmt.Sprintf("Service is running (PID %d): %s", st.PID, describeProgram(st.Program)))
			case st.Loaded:
				slog.Info(fmt.Sprintf("Service is installed but the daemon is not running (last exit code %d); 'overseer start' starts it", st.LastExitCode))
			default:
				slog.Warn("Service definition exists but is not loaded; run 'overseer service install' again")
			}
		},
	}
}

// describeProgram shows what the service actually runs: the program link
// and, when it is one, where it currently points.
func describeProgram(program string) string {
	if target, err := os.Readlink(program); err == nil {
		return fmt.Sprintf("%s -> %s", program, target)
	}
	return program
}
