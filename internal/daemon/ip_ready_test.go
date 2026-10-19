package daemon

import (
	"context"
	"log/slog"
	"os"
	"sync/atomic"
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
