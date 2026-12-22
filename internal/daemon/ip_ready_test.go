package daemon

import (
	"context"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"go.olrik.dev/overseer/internal/awareness/state"
	"go.olrik.dev/overseer/internal/core"
)

func TestStartTunnelWhenIPReady_TunnelAlreadyExists(t *testing.T) {
	quietLogger(t)

	oldConfig := core.Config
	t.Cleanup(func() { core.Config = oldConfig })
	core.Config = &core.Configuration{
		Companion: core.CompanionSettings{HistorySize: 50},
		Tunnels:   map[string]*core.TunnelConfig{},
		SSH:       core.SSHConfig{},
	}

	d := New()
	d.ctx, d.cancelFunc = context.WithCancel(context.Background())
	t.Cleanup(d.cancelFunc)

	// Pre-populate a tunnel so the method returns immediately
	d.tunnels["existing-tunnel"] = Tunnel{
		Hostname: "test.example.com",
		Pid:      99999,
		State:    StateConnected,
	}

	// This should return immediately because the tunnel already exists
	d.startTunnelWhenIPReady("existing-tunnel", "")
}

// Aliases used for spawning real ssh end with a trailing dot: that makes the
// name fully qualified so the resolver skips DNS search domains, and the
// lookup fails immediately instead of matching a wildcard record and hanging
// in a TCP connect until the OS timeout.
func TestStartTunnelWhenIPReady_IPAlreadyKnown(t *testing.T) {
	quietLogger(t)

	old := stateOrchestrator
	t.Cleanup(func() { stateOrchestrator = old })
	stateOrchestrator = nil // nil orchestrator = IP always "known"

	oldConfig := core.Config
	t.Cleanup(func() { core.Config = oldConfig })
	core.Config = &core.Configuration{
		Companion: core.CompanionSettings{HistorySize: 50},
		Tunnels:   map[string]*core.TunnelConfig{},
		SSH:       core.SSHConfig{},
	}

	d := New()
	d.ctx, d.cancelFunc = context.WithCancel(context.Background())
	t.Cleanup(d.cancelFunc)

	// With nil orchestrator, isPublicIPKnown returns true immediately
	// startTunnelWhenIPReady will call startTunnel which will fail (no SSH)
	// but the code path is exercised
	d.startTunnelWhenIPReady("test-tunnel.", "")
}

// A public IP seen in a single reading is not enough to gate a connect on:
// a flapping uplink can contradict it seconds later, and the SSH Match rules
// would then have picked the wrong endpoint. The address must be settled.
func TestIsPublicIPKnown_RequiresSettledIP(t *testing.T) {
	quietLogger(t)

	old := stateOrchestrator
	t.Cleanup(func() { stateOrchestrator = old })

	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.Level(99)}))
	orch := state.NewOrchestrator(state.OrchestratorConfig{Logger: logger})

	online := true
	orch.RestoreSensorCache([]state.SensorCacheEntry{
		{Sensor: "tcp", Timestamp: time.Now().Format(time.RFC3339Nano), Online: &online},
		{Sensor: "public_ipv4", Timestamp: time.Now().Format(time.RFC3339Nano), IP: "1.2.3.4", Value: "1.2.3.4"},
	})
	stateOrchestrator = orch

	d := New()
	if d.isPublicIPKnown() {
		t.Error("expected a public IP backed by a single reading to not count as known")
	}
}

// Automatic connects must sit out a flapping uplink: the address has to be
// known and must not have switched straight from another usable address
// within the settle period. Startup and ordinary network changes come from
// offline or nothing, never register as a switch, and connect at once.
func TestIsPublicIPStable(t *testing.T) {
	quietLogger(t)

	cases := []struct {
		name       string
		ready      bool
		lastSwitch time.Time
		want       bool
	}{
		{"known and never switched", true, time.Time{}, true},
		{"known but switched moments ago", true, time.Now().Add(-5 * time.Second), false},
		{"known and switch has settled", true, time.Now().Add(-autoConnectSettlePeriod - time.Second), true},
		{"not known", false, time.Time{}, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := &Daemon{}
			d.ipReady = func() bool { return tc.ready }
			d.publicIPLastSwitch = func() time.Time { return tc.lastSwitch }
			if got := d.isPublicIPStable(); got != tc.want {
				t.Errorf("expected %v, got %v", tc.want, got)
			}
		})
	}
}

// deferredConnectDaemon builds a daemon whose public IP is never ready, with
// an orchestrator installed so the current context can be consulted. Returns
// the daemon and the context name the orchestrator currently reports.
func deferredConnectDaemon(t *testing.T) (*Daemon, string) {
	t.Helper()

	old := stateOrchestrator
	t.Cleanup(func() { stateOrchestrator = old })

	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.Level(99)}))
	orch := state.NewOrchestrator(state.OrchestratorConfig{Logger: logger})
	online := true
	orch.RestoreSensorCache([]state.SensorCacheEntry{
		{Sensor: "tcp", Timestamp: time.Now().Format(time.RFC3339Nano), Online: &online},
	})
	stateOrchestrator = orch

	oldConfig := core.Config
	t.Cleanup(func() { core.Config = oldConfig })
	core.Config = &core.Configuration{
		Companion: core.CompanionSettings{HistorySize: 50},
		Tunnels:   map[string]*core.TunnelConfig{},
		SSH:       core.SSHConfig{},
	}

	d := New()
	t.Cleanup(d.cancelFunc)
	d.ipReady = func() bool { return false }
	d.publicIPLastSwitch = func() time.Time { return time.Time{} }

	return d, orch.GetCurrentState().Context
}

// runDeferred runs startTunnelWhenIPReady and fails the test if it is still
// waiting after the given time.
func runDeferred(t *testing.T, d *Daemon, alias, ctx string, within time.Duration) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		d.startTunnelWhenIPReady(alias, ctx)
	}()
	select {
	case <-done:
	case <-time.After(within):
		t.Fatalf("startTunnelWhenIPReady still waiting after %v", within)
	}
}

// A deferred connect belongs to the context that requested it. When the
// context has moved on, that change has its own handler, and this one must
// not connect into a context that may no longer want the tunnel.
func TestStartTunnelWhenIPReady_AbortsWhenContextMovesOn(t *testing.T) {
	quietLogger(t)
	d, current := deferredConnectDaemon(t)

	runDeferred(t, d, "moved-on.", current+"-stale", 5*time.Second)
}

// There is no timeout fallback any more, so daemon shutdown has to end the wait.
func TestStartTunnelWhenIPReady_StopsWhenDaemonStops(t *testing.T) {
	quietLogger(t)
	d, current := deferredConnectDaemon(t)

	go func() {
		time.Sleep(300 * time.Millisecond)
		d.cancelFunc()
	}()
	runDeferred(t, d, "daemon-stops.", current, 5*time.Second)
}

// Once the address is stable the deferred connect goes ahead. The trailing-dot
// alias makes the resulting ssh attempt fail fast.
func TestStartTunnelWhenIPReady_ConnectsOnceStable(t *testing.T) {
	quietLogger(t)
	d, current := deferredConnectDaemon(t)

	var ready int32
	d.ipReady = func() bool { return atomic.LoadInt32(&ready) == 1 }
	go func() {
		time.Sleep(300 * time.Millisecond)
		atomic.StoreInt32(&ready, 1)
	}()

	runDeferred(t, d, "becomes-stable.", current, 10*time.Second)
}

// enableFastRetries turns on auto-reconnect with the given retry budget and a
// backoff short enough for a test to sit through.
func enableFastRetries(maxRetries int) {
	core.Config.SSH = core.SSHConfig{
		ReconnectEnabled: true,
		InitialBackoff:   "10ms",
		MaxBackoff:       "20ms",
		BackoffFactor:    2,
		MaxRetries:       maxRetries,
	}
}

// countLogs returns how many recorded messages contain the given text.
func countLogs(h *recordingHandler, text string) int {
	n := 0
	for _, r := range h.Records() {
		if strings.Contains(r.Message, text) {
			n++
		}
	}
	return n
}

// waitForLogs waits until at least want recorded messages contain the given
// text, and fails the test if that has not happened within the given time.
func waitForLogs(t *testing.T, h *recordingHandler, text string, want int, within time.Duration) {
	t.Helper()
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		if countLogs(h, text) >= want {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("expected %d log messages containing %q within %v, got %d", want, text, within, countLogs(h, text))
}

// A deferred connect that fails (the host is still booting, say) must not
// leave the tunnel down until the next context change. It retries with the
// same backoff and retry budget as a tunnel that dropped.
func TestStartTunnelWhenIPReady_RetriesFailedConnect(t *testing.T) {
	logs := recordLogs(t)
	d, current := deferredConnectDaemon(t)
	d.ipReady = func() bool { return true }
	enableFastRetries(2)

	runDeferred(t, d, "retry-deferred.", current, 30*time.Second)

	if got := countLogs(logs, "Attempting to start tunnel for 'retry-deferred.'"); got != 3 {
		t.Errorf("expected the first attempt plus 2 retries, got %d attempts", got)
	}
	if got := countLogs(logs, "Tunnel 'retry-deferred.' exceeded max retry attempts (2)"); got != 1 {
		t.Errorf("expected giving up to be logged once, got %d", got)
	}
}

// With auto-reconnect disabled a failed deferred connect is not retried.
func TestStartTunnelWhenIPReady_NoRetryWhenReconnectDisabled(t *testing.T) {
	logs := recordLogs(t)
	d, current := deferredConnectDaemon(t)
	d.ipReady = func() bool { return true }
	enableFastRetries(2)
	core.Config.SSH.ReconnectEnabled = false

	runDeferred(t, d, "no-retry.", current, 30*time.Second)

	if got := countLogs(logs, "Attempting to start tunnel for 'no-retry.'"); got != 1 {
		t.Errorf("expected a single attempt, got %d", got)
	}
}

// A retry that is waiting out its backoff must not outlive the daemon.
func TestStartTunnelWhenIPReady_RetryBackoffStopsWhenDaemonStops(t *testing.T) {
	logs := recordLogs(t)
	d, current := deferredConnectDaemon(t)
	d.ipReady = func() bool { return true }
	enableFastRetries(2)
	core.Config.SSH.InitialBackoff = "1h"
	core.Config.SSH.MaxBackoff = "1h"

	done := make(chan struct{})
	go func() {
		defer close(done)
		d.startTunnelWhenIPReady("backoff-stops.", current)
	}()

	waitForLogs(t, logs, "Tunnel 'backoff-stops.' will reconnect in", 1, 30*time.Second)
	d.cancelFunc()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("startTunnelWhenIPReady still waiting out its backoff after the daemon stopped")
	}
}

// A connect made straight from a context change (public IP already stable)
// gets the same retries as a deferred one when its first attempt fails.
func TestHandleNewContextChange_RetriesFailedConnect(t *testing.T) {
	logs := recordLogs(t)
	d, current := deferredConnectDaemon(t)
	d.ipReady = func() bool { return true }
	enableFastRetries(2)
	core.Config.Tunnels["retry-direct."] = &core.TunnelConfig{Name: "retry-direct."}

	from := state.StateSnapshot{Context: current + "-previous", Location: "unknown"}
	to := state.StateSnapshot{Context: current, Location: "unknown", Online: true}
	rule := &state.Rule{
		Name: current,
		Actions: state.RuleActions{
			Connect: []string{"retry-direct."},
		},
	}

	d.handleNewContextChange(from, to, rule)

	waitForLogs(t, logs, "Tunnel 'retry-direct.' exceeded max retry attempts (2)", 1, 30*time.Second)
	if got := countLogs(logs, "Attempting to start tunnel for 'retry-direct.'"); got != 3 {
		t.Errorf("expected the first attempt plus 2 retries, got %d attempts", got)
	}
}

// startFailingAutoConnect runs a deferred connect whose first attempt fails
// and whose retry is an hour away, and returns once that retry is scheduled.
// The returned channel closes when the deferred connect has ended.
func startFailingAutoConnect(t *testing.T, logs *recordingHandler, alias string) (*Daemon, <-chan struct{}) {
	t.Helper()
	d, current := deferredConnectDaemon(t)
	d.ipReady = func() bool { return true }
	enableFastRetries(2)
	core.Config.SSH.InitialBackoff = "1h"
	core.Config.SSH.MaxBackoff = "1h"

	done := make(chan struct{})
	go func() {
		defer close(done)
		d.startTunnelWhenIPReady(alias, current)
	}()
	// The deferred connect must not outlive the test and its configuration.
	t.Cleanup(func() {
		d.cancelFunc()
		<-done
	})
	waitForLogs(t, logs, "Tunnel '"+alias+"' will reconnect in", 1, 30*time.Second)
	return d, done
}

// expectEnded fails the test if the deferred connect has not ended in time.
func expectEnded(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the automatic connect is still running")
	}
}

// A tunnel waiting to retry a failed automatic connect shows up in the
// status like a dropped tunnel does: reconnecting, with its attempt number
// and the time of the next attempt.
func TestAutoConnectRetry_ShowsInStatus(t *testing.T) {
	logs := recordLogs(t)
	d, _ := startFailingAutoConnect(t, logs, "status-retry.")

	resp := d.getStatus()
	statuses, ok := resp.Data.([]DaemonStatus)
	if !ok {
		t.Fatalf("expected status data, got %T", resp.Data)
	}
	var found *DaemonStatus
	for i := range statuses {
		if statuses[i].Hostname == "status-retry." {
			found = &statuses[i]
		}
	}
	if found == nil {
		t.Fatal("expected the waiting tunnel to be listed in the status")
	}
	if found.State != StateReconnecting {
		t.Errorf("expected state %q, got %q", StateReconnecting, found.State)
	}
	if found.RetryCount != 1 {
		t.Errorf("expected retry count 1, got %d", found.RetryCount)
	}
	if found.NextRetry == "" {
		t.Error("expected the time of the next attempt")
	}
	if found.DisconnectedTime == "" {
		t.Error("expected the time the tunnel has been down since")
	}
}

// Disconnecting a tunnel that is waiting to retry cancels the retry, and
// with no process to kill that is not an error.
func TestAutoConnectRetry_DisconnectCancels(t *testing.T) {
	logs := recordLogs(t)
	d, done := startFailingAutoConnect(t, logs, "cancel-retry.")

	resp := d.stopTunnel("cancel-retry.", false)
	for _, msg := range resp.Messages {
		if msg.Status == "ERROR" {
			t.Errorf("expected no error from disconnecting a waiting tunnel, got %q", msg.Message)
		}
	}

	expectEnded(t, done)
	if got := countLogs(logs, "Attempting to start tunnel for 'cancel-retry.'"); got != 1 {
		t.Errorf("expected no attempt after the disconnect, got %d attempts", got)
	}
}

// A connect request for a tunnel that is waiting to retry is the next
// attempt: it must not be turned away as "already in progress" for the
// length of the backoff.
func TestAutoConnectRetry_ConnectTakesOver(t *testing.T) {
	logs := recordLogs(t)
	d, done := startFailingAutoConnect(t, logs, "takeover-retry.")

	d.startTunnel("takeover-retry.", nil)

	if got := countLogs(logs, "Attempting to start tunnel for 'takeover-retry.'"); got != 2 {
		t.Errorf("expected the connect to make a second attempt, got %d attempts", got)
	}
	expectEnded(t, done)
}

// Resetting the retry counters gives a waiting tunnel a fresh start: it
// tries again at once instead of sitting out the rest of its backoff.
func TestAutoConnectRetry_ResetRetriesTriesAgain(t *testing.T) {
	logs := recordLogs(t)
	d, _ := startFailingAutoConnect(t, logs, "reset-retry.")

	d.resetRetries()

	waitForLogs(t, logs, "Attempting to start tunnel for 'reset-retry.'", 2, 30*time.Second)
}

// When the context that asked for the tunnel has moved on, a waiting tunnel
// is dropped from the status along with its retry.
func TestAutoConnectRetry_ContextMovesOn(t *testing.T) {
	quietLogger(t)
	d, current := deferredConnectDaemon(t)
	d.ipReady = func() bool { return true }
	enableFastRetries(2)
	core.Config.SSH.InitialBackoff = "1h"
	core.Config.SSH.MaxBackoff = "1h"

	if !d.scheduleAutoConnectRetry("moved-on-retry.", 0, time.Now()) {
		t.Fatal("expected a retry to be scheduled")
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		d.autoConnectTunnel("moved-on-retry.", current+"-stale", true)
	}()
	expectEnded(t, done)

	d.mu.Lock()
	_, exists := d.tunnels["moved-on-retry."]
	d.mu.Unlock()
	if exists {
		t.Error("expected the waiting tunnel to be removed")
	}
}

// setOnline flips the online state reported by the installed orchestrator.
func setOnline(online bool) {
	stateOrchestrator.RestoreSensorCache([]state.SensorCacheEntry{
		{Sensor: "tcp", Timestamp: time.Now().Format(time.RFC3339Nano), Online: &online},
	})
}

// A tunnel that drops while the machine is offline stays down only until the
// machine is back online: its monitor waits and then reconnects, whether or
// not a context rule lists the tunnel.
func TestMonitorTunnel_ReconnectsWhenBackOnline(t *testing.T) {
	logs := recordLogs(t)
	d, _ := deferredConnectDaemon(t)
	d.ipReady = func() bool { return true }
	enableFastRetries(1)
	setOnline(false)

	cmd := exec.Command("true")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		t.Fatalf("failed to start process: %v", err)
	}
	d.tunnels["back-online."] = Tunnel{
		Hostname:      "back-online.",
		Pid:           cmd.Process.Pid,
		Cmd:           cmd,
		State:         StateConnected,
		AutoReconnect: true,
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		d.monitorTunnel("back-online.")
	}()
	t.Cleanup(func() {
		d.cancelFunc()
		<-done
	})

	waitForLogs(t, logs, "Tunnel 'back-online.' not reconnecting - currently offline", 1, 10*time.Second)

	d.mu.Lock()
	tunnel, exists := d.tunnels["back-online."]
	d.mu.Unlock()
	if !exists || tunnel.State != StateDisconnected {
		t.Fatalf("expected the tunnel to be listed as disconnected while offline, got exists=%v state=%q", exists, tunnel.State)
	}
	if got := countLogs(logs, "Attempting to reconnect tunnel 'back-online.'"); got != 0 {
		t.Fatalf("expected no reconnect attempt while offline, got %d", got)
	}

	setOnline(true)

	waitForLogs(t, logs, "Attempting to reconnect tunnel 'back-online.'", 1, 10*time.Second)
}

// The same holds for a tunnel adopted from a previous daemon.
func TestMonitorAdoptedTunnel_ReconnectsWhenBackOnline(t *testing.T) {
	logs := recordLogs(t)
	d, _ := deferredConnectDaemon(t)
	d.ipReady = func() bool { return true }
	enableFastRetries(1)
	setOnline(false)

	const deadPID = 999999999
	d.tunnels["adopted-online."] = Tunnel{
		Hostname:      "adopted-online.",
		Pid:           deadPID,
		State:         StateConnected,
		AutoReconnect: true,
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		d.monitorAdoptedTunnel("adopted-online.", deadPID)
	}()
	t.Cleanup(func() {
		d.cancelFunc()
		<-done
	})

	waitForLogs(t, logs, "Adopted tunnel not reconnecting - currently offline", 1, 15*time.Second)
	setOnline(true)
	waitForLogs(t, logs, "Attempting to reconnect adopted tunnel", 1, 10*time.Second)
}
