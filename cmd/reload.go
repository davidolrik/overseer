package cmd

import (
	"fmt"
	"log/slog"

	"github.com/spf13/cobra"
	"go.olrik.dev/overseer/internal/core"
	"go.olrik.dev/overseer/internal/daemon"
	"go.olrik.dev/overseer/internal/service"
)

func NewReloadCommand() *cobra.Command {
	var quiet bool

	cmd := &cobra.Command{
		Use:   "reload",
		Short: "Reload the overseer daemon without disconnecting tunnels (hot reload)",
		Long: `Reload the overseer daemon with zero downtime.

This command performs a hot reload by:
1. Saving the state of all active SSH tunnels
2. Gracefully stopping the current daemon
3. Starting a new daemon that adopts the existing tunnel processes

The SSH tunnel processes continue running throughout the reload, providing
zero downtime. This is ideal for upgrading overseer without interrupting
active connections.

If the hot reload fails (e.g., PIDs can't be validated), tunnels will be
reconnected automatically based on security context rules.`,
		Args: cobra.NoArgs,
		Run: func(cmd *cobra.Command, args []string) {
			// Check if daemon is running
			_, err := daemon.SendCommand("STATUS")
			if err != nil {
				if !quiet {
					slog.Error("Daemon is not running. Use 'overseer start' instead.")
				}
				return
			}

			if !quiet {
				slog.Info("Reloading daemon (hot reload - tunnels will be preserved)...")
			}

			previousPID, _ := daemon.DaemonPID()

			// Under the service, the replacement is whatever the program link
			// points at, so point it at this overseer first: that is how an
			// upgraded install takes over with a plain reload.
			if st, err := service.Status(); err == nil && st.Loaded {
				if st.Program == service.ProgramLink(core.Config.ConfigPath) {
					if err := daemon.AdoptServiceProgram(); err != nil && !quiet {
						slog.Warn(fmt.Sprintf("Could not point the service at this executable: %v", err))
					}
				} else if !quiet {
					slog.Warn(fmt.Sprintf("The service runs %s directly; run 'overseer service install' once so upgrades can be picked up with a reload", st.Program))
				}
			}

			// Send RELOAD command to trigger state save before shutdown
			_, err = daemon.SendCommand("RELOAD")
			if err != nil {
				if !quiet {
					slog.Error(fmt.Sprintf("Failed to send reload command: %v", err))
				}
				return
			}

			if st, err := service.Status(); err == nil && st.Loaded {
				// The service manager starts the replacement on its own as
				// soon as the old daemon exits, so what marks the end of the
				// reload is a different daemon answering, not silence.
				if err := daemon.WaitForDaemonReplacement(previousPID); err != nil {
					if !quiet {
						slog.Error(fmt.Sprintf("Daemon failed to come back: %v", err))
					}
					return
				}
			} else {
				// Wait for daemon to fully stop
				if err := daemon.WaitForDaemonStop(); err != nil {
					if !quiet {
						slog.Warn(fmt.Sprintf("Daemon stop verification failed: %v", err))
					}
				}

				// Start new daemon (uses same logic as 'overseer start')
				if err := daemon.LaunchDaemon(true); err != nil {
					if !quiet {
						slog.Error(fmt.Sprintf("Failed to start daemon: %v", err))
					}
					return
				}
			}

			if !quiet {
				slog.Info("Daemon reloaded successfully (tunnels preserved)")
			}
		},
	}

	cmd.Flags().BoolVarP(&quiet, "quiet", "q", false, "Suppress output")

	return cmd
}
