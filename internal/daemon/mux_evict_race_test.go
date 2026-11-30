package daemon

import (
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"go.olrik.dev/overseer/internal/core"
	"go.olrik.dev/overseer/internal/db"
)

// installSlowTunnelSSH puts an ssh wrapper first on PATH that delays only the
// daemon's own tunnel process (recognised by its overseer-daemon tag) before
// handing over to the real ssh. Every other ssh call (-G, -O check, -O exit,
// the competitor) runs at full speed, so a competitor reliably wins the race
// to become ControlMaster after an eviction.
func installSlowTunnelSSH(t *testing.T, delay time.Duration) {
	t.Helper()
	realSSH, err := exec.LookPath("ssh")
	if err != nil {
		t.Fatalf("ssh not found: %v", err)
	}
	binDir := t.TempDir()
	script := "#!/bin/sh\n" +
		"case \" $* \" in\n" +
		"  *overseer-daemon=*) sleep " + fmtSeconds(delay) + " ;;\n" +
		"esac\n" +
		"exec \"" + realSSH + "\" \"$@\"\n"
	if err := os.WriteFile(filepath.Join(binDir, "ssh"), []byte(script), 0755); err != nil {
		t.Fatalf("write ssh wrapper: %v", err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func fmtSeconds(d time.Duration) string {
	return strings.TrimSuffix(strings.TrimSuffix(d.String(), "0s"), "s")
}

// appendSSHConfig adds raw lines to the Host block of a generated ssh config.
func appendSSHConfig(t *testing.T, configPath string, lines ...string) {
	t.Helper()
	existing, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatalf("read ssh config: %v", err)
	}
	updated := strings.TrimRight(string(existing), "\n") + "\n"
	for _, line := range lines {
		updated += "    " + line + "\n"
	}
	if err := os.WriteFile(configPath, []byte(updated), 0600); err != nil {
		t.Fatalf("write ssh config: %v", err)
	}
}

// startReappearingMaster runs a foreign client that connects to alias with
// ControlMaster auto `connections` times in a row, so that each time its
// master is evicted it comes straight back, the way a ProxyJump user
// reconnects after losing its jump host. It returns once a master other than
// previousMaster (0 for none) is up.
func startReappearingMaster(t *testing.T, configPath, alias string, connections, previousMaster int) {
	t.Helper()
	script := strings.TrimSuffix(strings.Repeat(`ssh -F "$1" -N "$2"; `, connections), "; ")
	competitor := exec.Command("sh", "-c", script, "sh", configPath, alias)
	competitor.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := competitor.Start(); err != nil {
		t.Fatalf("start competitor: %v", err)
	}
	t.Cleanup(func() {
		syscall.Kill(-competitor.Process.Pid, syscall.SIGKILL)
		competitor.Wait()
	})

	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if pid, alive, err := checkMuxMaster(alias, configPath); err == nil && alive && pid != previousMaster {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("competitor never became ControlMaster")
}

// muxRaceConfig gives the test server's ssh config a ControlMaster socket and
// a forward, the setup in which clients race to own the tunnel's port.
func muxRaceConfig(t *testing.T, configPath string) {
	t.Helper()
	// macOS caps a unix socket path at 104 bytes; t.TempDir() is too long.
	sockDir, err := os.MkdirTemp("", "ovsmux")
	if err != nil {
		t.Fatalf("mkdtemp: %v", err)
	}
	t.Cleanup(func() { os.RemoveAll(sockDir) })

	appendSSHConfig(t, configPath,
		"ControlMaster auto",
		"ControlPath "+filepath.Join(sockDir, "m"),
		"LocalForward "+itoa(freeTCPPort(t))+" 127.0.0.1:1",
	)
}

// A forced connect evicts the foreign ControlMaster, but a client waiting on
// the same alias can reconnect and become the new master before our ssh has
// authenticated. The forced connect must then evict that one too and end up
// as the master itself, rather than fail with "port already in use".
func TestStartTunnelStreaming_ForceOwnsTunnelWhenMasterReappears(t *testing.T) {
	d, srv, alias := setupTestDaemon(t)
	defer srv.Stop()

	muxRaceConfig(t, srv.SSHConfigPath())
	installSlowTunnelSSH(t, time.Second)
	startReappearingMaster(t, srv.SSHConfigPath(), alias, 2, 0)

	resp := d.startTunnelStreaming(alias, nil, nil, true)
	t.Cleanup(func() { d.stopTunnel(alias, false) })

	// The competitor must actually have taken the alias after the first
	// eviction, and the connect must have noticed and evicted it again:
	// otherwise this test proves nothing about the race.
	retried := false
	for _, msg := range resp.Messages {
		if msg.Status == "ERROR" {
			t.Errorf("forced connect reported an error: %s", msg.Message)
		}
		if msg.Status == "WARN" && strings.Contains(msg.Message, "lost its ControlMaster") {
			retried = true
		}
	}
	if !retried {
		t.Errorf("expected the connect to report evicting a reappeared master and retrying, got %+v", resp.Messages)
	}

	d.mu.Lock()
	tunnel, exists := d.tunnels[alias]
	d.mu.Unlock()
	if !exists {
		t.Fatal("expected the tunnel to be tracked after a forced connect")
	}
	if tunnel.State != StateConnected {
		t.Errorf("expected state %q, got %q", StateConnected, tunnel.State)
	}

	pid, alive, err := checkMuxMaster(alias, srv.SSHConfigPath())
	if err != nil || !alive {
		t.Fatalf("expected a live ControlMaster after the forced connect (alive=%v err=%v)", alive, err)
	}
	if pid != tunnel.Pid {
		t.Errorf("ControlMaster is pid %d, but the tunnel we own is pid %d", pid, tunnel.Pid)
	}
}

func freeTCPPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	return port
}

// The automatic reconnect faces the same race as a forced connect: when the
// tunnel drops, the clients that were multiplexed through it reconnect within
// a second or two and one of them becomes ControlMaster. The reconnect must
// evict that master, and if another client takes its place before our ssh
// has authenticated, evict that one too, so the tunnel ends up owned by the
// daemon again instead of burning its retries on joining someone else's
// connection.
func TestMonitorTunnel_ReconnectOwnsTunnelWhenMasterReappears(t *testing.T) {
	d, srv, alias := setupTestDaemon(t)
	defer srv.Stop()
	setOnlineOrchestrator(t)

	database, err := db.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("failed to open database: %v", err)
	}
	t.Cleanup(func() { database.Close() })
	d.database = database

	core.Config.SSH = core.SSHConfig{
		ReconnectEnabled: true,
		MaxRetries:       3,
		InitialBackoff:   "1s",
		MaxBackoff:       "2s",
		BackoffFactor:    2,
	}

	muxRaceConfig(t, srv.SSHConfigPath())
	installSlowTunnelSSH(t, time.Second)

	resp := d.startTunnel(alias, nil)
	t.Cleanup(func() { d.stopTunnel(alias, false) })
	for _, msg := range resp.Messages {
		if msg.Status == "ERROR" {
			t.Fatalf("initial connect failed: %s", msg.Message)
		}
	}
	d.mu.Lock()
	original := d.tunnels[alias]
	d.mu.Unlock()

	// The tunnel drops the way a keepalive timeout drops it: ssh exits and
	// removes its socket. A waiting client takes the alias before the
	// reconnect backoff has elapsed, and comes back once more when evicted.
	if err := original.Cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("terminate tunnel ssh: %v", err)
	}
	startReappearingMaster(t, srv.SSHConfigPath(), alias, 2, original.Pid)

	deadline := time.Now().Add(30 * time.Second)
	var tunnel Tunnel
	for {
		d.mu.Lock()
		tunnel = d.tunnels[alias]
		d.mu.Unlock()
		if tunnel.State == StateConnected && tunnel.Pid != original.Pid {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("tunnel never reconnected; last state %q pid %d, events %v",
				tunnel.State, tunnel.Pid, countTunnelEvents(t, database, alias))
		}
		time.Sleep(100 * time.Millisecond)
	}

	pid, alive, err := checkMuxMaster(alias, srv.SSHConfigPath())
	if err != nil || !alive {
		t.Fatalf("expected a live ControlMaster after the reconnect (alive=%v err=%v)", alive, err)
	}
	if pid != tunnel.Pid {
		t.Errorf("ControlMaster is pid %d, but the reconnected tunnel is pid %d", pid, tunnel.Pid)
	}

	counts := countTunnelEvents(t, database, alias)
	if counts["reconnect"] != 1 {
		t.Errorf("expected exactly one successful reconnect, got %v", counts)
	}
	if counts["reconnect_failed"] != 0 {
		t.Errorf("losing the ControlMaster race must be retried in place, not counted as a failed attempt: %v", counts)
	}
}
