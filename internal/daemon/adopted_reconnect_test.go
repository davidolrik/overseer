package daemon

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"go.olrik.dev/overseer/internal/core"
	"go.olrik.dev/overseer/internal/db"
)

// startRefusingSSHHost listens on a free port and closes every connection the
// moment it arrives, so an ssh pointed at it fails fast with a closed
// handshake. Returns an ssh config path with a Host entry for alias.
func startRefusingSSHHost(t *testing.T, alias string) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			conn.Close()
		}
	}()

	port := ln.Addr().(*net.TCPAddr).Port
	configPath := filepath.Join(t.TempDir(), "ssh_config")
	config := "Host " + alias + "\n" +
		"    HostName 127.0.0.1\n" +
		"    Port " + itoa(port) + "\n" +
		"    StrictHostKeyChecking no\n" +
		"    UserKnownHostsFile /dev/null\n"
	if err := os.WriteFile(configPath, []byte(config), 0600); err != nil {
		t.Fatalf("write ssh config: %v", err)
	}
	return configPath
}

func itoa(n int) string {
	return fmt.Sprint(n)
}

// countTunnelEvents returns how many recorded events for alias have each type.
func countTunnelEvents(t *testing.T, database *db.DB, alias string) map[string]int {
	t.Helper()
	events, err := database.GetRecentTunnelEvents(100)
	if err != nil {
		t.Fatalf("read tunnel events: %v", err)
	}
	counts := map[string]int{}
	for _, e := range events {
		if e.TunnelAlias == alias {
			counts[e.EventType]++
		}
	}
	return counts
}

// When an adopted tunnel dies and its reconnect fails, the monitor must keep
// retrying with the configured backoff until max_retries, exactly as it does
// for a tunnel the daemon started itself. The host here closes every
// connection, so each attempt fails straight away.
func TestMonitorAdoptedTunnel_RetriesUntilMaxRetriesAfterFailedReconnect(t *testing.T) {
	quietLogger(t)
	setOnlineOrchestrator(t)
	t.Setenv("SSH_AUTH_SOCK", "")

	const alias = "adopted-flaky"
	configPath := startRefusingSSHHost(t, alias)

	tmpDir := t.TempDir()
	database, err := db.Open(filepath.Join(tmpDir, "test.db"))
	if err != nil {
		t.Fatalf("failed to open database: %v", err)
	}
	t.Cleanup(func() { database.Close() })

	oldConfig := core.Config
	t.Cleanup(func() { core.Config = oldConfig })
	core.Config = &core.Configuration{
		ConfigPath: tmpDir,
		Companion:  core.CompanionSettings{HistorySize: 50},
		Tunnels:    map[string]*core.TunnelConfig{},
		SSH: core.SSHConfig{
			ReconnectEnabled: true,
			MaxRetries:       2,
			InitialBackoff:   "100ms",
			MaxBackoff:       "200ms",
			BackoffFactor:    2,
		},
	}

	d := New()
	d.ctx, d.cancelFunc = context.WithCancel(context.Background())
	t.Cleanup(d.cancelFunc)
	d.database = database
	d.SetSSHConfigFile(configPath)

	const deadPID = 999999999
	d.tunnels[alias] = Tunnel{
		Hostname:      alias,
		Pid:           deadPID,
		Cmd:           nil,
		State:         StateConnected,
		AutoReconnect: true,
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		d.monitorAdoptedTunnel(alias, deadPID)
	}()

	select {
	case <-done:
	case <-time.After(40 * time.Second):
		t.Fatal("monitorAdoptedTunnel did not return in time")
	}

	counts := countTunnelEvents(t, database, alias)
	if counts["connect_failed"] != 2 {
		t.Errorf("expected 2 connect attempts (max_retries), got %d: %v", counts["connect_failed"], counts)
	}
	if counts["max_retries_exceeded"] != 1 {
		t.Errorf("expected the monitor to give up with max_retries_exceeded, got %v", counts)
	}

	d.mu.Lock()
	_, exists := d.tunnels[alias]
	d.mu.Unlock()
	if exists {
		t.Error("expected the tunnel entry to be removed once retries are exhausted")
	}
}
