package daemon

import (
	"fmt"
	"log/slog"
	"os"

	"go.olrik.dev/overseer/internal/core"
)

// armHandover records that the next termination signal is part of a handover
// to another daemon, so tunnels and companions must be left running for it to
// adopt. It is set by the HANDOVER command, which the client sends right
// before re-registering the service.
func (d *Daemon) armHandover() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.handover = true
}

func (d *Daemon) handoverArmed() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.handover
}

// terminationPreservesTunnels decides what a termination signal means: a
// plain stop, which disconnects everything, or a handover, which leaves the
// tunnels for the next daemon.
func (d *Daemon) terminationPreservesTunnels() bool {
	return d.handoverArmed()
}

// saveStateForHandover persists tunnel, companion and sensor state for the
// daemon that takes over. Only the tunnel state is required; the rest is
// best effort.
func (d *Daemon) saveStateForHandover() error {
	if err := d.SaveTunnelState(); err != nil {
		slog.Error("Failed to save tunnel state", "error", err)
		return err
	}
	if err := d.companionMgr.SaveCompanionState(); err != nil {
		slog.Error("Failed to save companion state", "error", err)
	}
	if err := SaveSensorState(); err != nil {
		slog.Error("Failed to save sensor state", "error", err)
	}
	slog.Info("State saved successfully")
	return nil
}

// exitPreservingTunnels ends this daemon without touching its tunnels and
// companions, which survive thanks to their own sessions and are adopted by
// the next daemon. It never returns.
func (d *Daemon) exitPreservingTunnels(code int) {
	slog.Info("Shutting down for hot reload (preserving tunnels)...")

	// Stop state orchestrator
	stopStateOrchestrator()

	// Cancel context to stop background tasks
	if d.cancelFunc != nil {
		d.cancelFunc()
	}

	// Log daemon stop event (but don't log tunnel disconnects - they're not disconnecting!)
	if d.database != nil {
		version := core.FormatVersion(core.Version)
		tunnelCount := len(d.tunnels)
		details := fmt.Sprintf("daemon stopped for hot reload - version: %s, PID: %d, preserved tunnels: %d", version, os.Getpid(), tunnelCount)
		if err := d.database.LogDaemonEvent("reload", details); err != nil {
			slog.Error("Failed to log daemon reload event", "error", err)
		}

		// Flush and close database
		if err := d.database.Flush(); err != nil {
			slog.Error("Failed to flush database during reload", "error", err)
		}
		if err := d.database.Close(); err != nil {
			slog.Error("Failed to close database during reload", "error", err)
		}
	}

	// Close listener to unblock Accept() loop
	if d.listener != nil {
		d.listener.Close()
	}

	// Exit WITHOUT killing tunnels/companions - they will be adopted by new daemon
	os.Exit(code)
}
