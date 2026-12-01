package state

import (
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// setManagerState is a test helper that directly sets the state manager's current state.
func setManagerState(m *StateManager, s StateSnapshot) {
	m.stateMu.Lock()
	defer m.stateMu.Unlock()
	m.currentState = s
}

func TestNewOrchestrator(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.Level(99)}))

	o := NewOrchestrator(OrchestratorConfig{
		Rules: []Rule{
			{
				Name:        "untrusted",
				DisplayName: "Untrusted",
				Conditions:  map[string][]string{},
			},
		},
		Locations: map[string]Location{
			"unknown": {
				Name:        "unknown",
				DisplayName: "Unknown",
			},
		},
		Logger: logger,
	})

	if o == nil {
		t.Fatal("expected non-nil orchestrator")
	}
	if o.manager == nil {
		t.Error("expected manager to be initialized")
	}
	if o.streamer == nil {
		t.Error("expected streamer to be initialized")
	}
	if o.ruleEngine == nil {
		t.Error("expected rule engine to be initialized")
	}
	if o.effects == nil {
		t.Error("expected effects processor to be initialized")
	}
}

func TestNewOrchestrator_DefaultConfig(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.Level(99)}))

	o := NewOrchestrator(OrchestratorConfig{
		Logger: logger,
	})

	if o == nil {
		t.Fatal("expected non-nil orchestrator")
	}
}

func TestOrchestrator_StartStop(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.Level(99)}))

	o := NewOrchestrator(OrchestratorConfig{
		Rules: []Rule{
			{Name: "untrusted", DisplayName: "Untrusted"},
		},
		Locations: map[string]Location{
			"unknown": {Name: "unknown", DisplayName: "Unknown"},
		},
		Logger: logger,
	})

	o.Start()

	// Give it a moment to stabilize
	time.Sleep(100 * time.Millisecond)

	o.Stop()
}

func TestOrchestrator_GetCurrentState(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.Level(99)}))

	o := NewOrchestrator(OrchestratorConfig{
		Logger: logger,
	})

	state := o.GetCurrentState()
	// Initial state should have default values
	if state.Online {
		t.Error("expected Online=false initially")
	}
}

func TestOrchestrator_IsOnline(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.Level(99)}))

	o := NewOrchestrator(OrchestratorConfig{
		Logger: logger,
	})

	if o.IsOnline() {
		t.Error("expected IsOnline=false initially")
	}
}

func TestOrchestrator_GetLogStreamer(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.Level(99)}))

	o := NewOrchestrator(OrchestratorConfig{
		Logger: logger,
	})

	if o.GetLogStreamer() == nil {
		t.Error("expected non-nil log streamer")
	}
}

func TestOrchestrator_GetRuleEngine(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.Level(99)}))

	o := NewOrchestrator(OrchestratorConfig{
		Rules:  []Rule{{Name: "test"}},
		Logger: logger,
	})

	re := o.GetRuleEngine()
	if re == nil {
		t.Error("expected non-nil rule engine")
	}
}

func TestOrchestrator_GetCurrentRule(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.Level(99)}))

	o := NewOrchestrator(OrchestratorConfig{
		Logger: logger,
	})

	rule := o.GetCurrentRule()
	if rule != nil {
		t.Error("expected nil current rule initially")
	}
}

func TestOrchestrator_HasEnvWriters(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.Level(99)}))

	t.Run("no writers", func(t *testing.T) {
		o := NewOrchestrator(OrchestratorConfig{
			Logger: logger,
		})
		if o.HasEnvWriters() {
			t.Error("expected HasEnvWriters=false")
		}
	})
}

func TestOrchestrator_LastWrittenPublicIPv4(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.Level(99)}))

	o := NewOrchestrator(OrchestratorConfig{
		Logger: logger,
	})

	if ip := o.LastWrittenPublicIPv4(); ip != "" {
		t.Errorf("expected empty string initially, got %q", ip)
	}
}

func TestOrchestrator_IsSuppressed(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.Level(99)}))

	o := NewOrchestrator(OrchestratorConfig{
		Logger: logger,
	})

	if o.IsSuppressed() {
		t.Error("expected IsSuppressed=false initially")
	}
}

func TestOrchestrator_SubscribeLogs(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.Level(99)}))

	o := NewOrchestrator(OrchestratorConfig{
		Logger: logger,
	})

	id, ch := o.SubscribeLogs(false)
	if ch == nil {
		t.Fatal("expected non-nil log channel")
	}

	// Emit an event and verify it arrives
	o.EmitSystemEvent("test_event", "test details")
	select {
	case entry := <-ch:
		if entry.Category != CategorySystem {
			t.Errorf("expected system category, got %v", entry.Category)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for log entry")
	}

	o.UnsubscribeLogs(id)
}

func TestOrchestrator_SubscribeLogsWithHistory(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.Level(99)}))

	o := NewOrchestrator(OrchestratorConfig{
		Logger: logger,
	})

	// Emit some events first
	o.EmitSystemEvent("event1", "details1")
	o.EmitSystemEvent("event2", "details2")

	id, ch := o.SubscribeLogsWithHistory(true, 10, LogDebug)
	if ch == nil {
		t.Fatal("expected non-nil log channel")
	}

	// Should receive replayed history
	count := 0
	timeout := time.After(time.Second)
loop:
	for {
		select {
		case <-ch:
			count++
		case <-timeout:
			break loop
		}
	}
	if count < 2 {
		t.Errorf("expected at least 2 replayed entries, got %d", count)
	}

	o.UnsubscribeLogs(id)
}

func TestOrchestrator_SubscribeState(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.Level(99)}))

	o := NewOrchestrator(OrchestratorConfig{
		Logger: logger,
	})

	ch := make(chan StateSnapshot, 1)
	o.SubscribeState(func(s StateSnapshot) {
		select {
		case ch <- s:
		default:
		}
	})

	// The subscription is registered; we can't easily trigger it without Start()
	// but we can verify it doesn't panic
}

func TestOrchestrator_SetHookEventLogger(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.Level(99)}))

	o := NewOrchestrator(OrchestratorConfig{
		Logger: logger,
	})

	// Should not panic
	o.SetHookEventLogger(func(identifier, eventType, details string) error {
		return nil
	})
}

func TestOrchestrator_SensorCacheRoundTrip(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.Level(99)}))

	o := NewOrchestrator(OrchestratorConfig{
		Logger: logger,
	})

	online := true
	o.RestoreSensorCache([]SensorCacheEntry{
		{
			Sensor:    "tcp",
			Timestamp: time.Now().Format(time.RFC3339Nano),
			Online:    &online,
		},
	})

	cache := o.GetSensorCache()
	if len(cache) != 1 {
		t.Fatalf("expected 1 cache entry, got %d", len(cache))
	}
	if cache[0].Sensor != "tcp" {
		t.Errorf("expected 'tcp', got %q", cache[0].Sensor)
	}
}

func TestOrchestrator_BuildSSHEnv(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.Level(99)}))

	t.Run("full state", func(t *testing.T) {
		o := NewOrchestrator(OrchestratorConfig{
			PreferredIP: "ipv4",
			Logger:      logger,
		})

		// Inject known state via sensor cache
		setManagerState(o.manager, StateSnapshot{
			Context:             "office",
			ContextDisplayName:  "Office",
			Location:            "hq",
			LocationDisplayName: "Headquarters",
			PublicIPv4:          net.ParseIP("203.0.113.1"),
			PublicIPv4TCP:       net.ParseIP("203.0.113.1"),
			PublicIPv4DNS:       net.ParseIP("198.51.100.1"),
			PublicIPv6:          net.ParseIP("2001:db8::1"),
			LocalIPv4:           net.ParseIP("192.168.1.50"),
			Environment: map[string]string{
				"MY_CUSTOM": "hello",
			},
		})

		env := o.BuildSSHEnv()

		expected := map[string]string{
			"OVERSEER_CONTEXT":              "office",
			"OVERSEER_CONTEXT_DISPLAY_NAME": "Office",
			"OVERSEER_LOCATION":             "hq",
			"OVERSEER_LOCATION_DISPLAY_NAME": "Headquarters",
			"OVERSEER_PUBLIC_IP":            "203.0.113.1",
			"OVERSEER_PUBLIC_IPV4":          "203.0.113.1",
			"OVERSEER_PUBLIC_IPV4_TCP":      "203.0.113.1",
			"OVERSEER_PUBLIC_IPV4_DNS":      "198.51.100.1",
			"OVERSEER_PUBLIC_IPV6":          "2001:db8::1",
			"OVERSEER_LOCAL_IP":             "192.168.1.50",
			"OVERSEER_LOCAL_IPV4":           "192.168.1.50",
			"MY_CUSTOM":                     "hello",
		}

		for key, want := range expected {
			got, ok := env[key]
			if !ok {
				t.Errorf("missing key %q", key)
			} else if got != want {
				t.Errorf("%s = %q, want %q", key, got, want)
			}
		}

		// Verify no unexpected keys
		if len(env) != len(expected) {
			t.Errorf("env has %d keys, want %d", len(env), len(expected))
			for k, v := range env {
				if _, ok := expected[k]; !ok {
					t.Errorf("unexpected key %q = %q", k, v)
				}
			}
		}
	})

	t.Run("preferred IP ipv6", func(t *testing.T) {
		o := NewOrchestrator(OrchestratorConfig{
			PreferredIP: "ipv6",
			Logger:      logger,
		})

		setManagerState(o.manager, StateSnapshot{
			PublicIPv4: net.ParseIP("203.0.113.1"),
			PublicIPv6: net.ParseIP("2001:db8::1"),
		})

		env := o.BuildSSHEnv()

		if env["OVERSEER_PUBLIC_IP"] != "2001:db8::1" {
			t.Errorf("OVERSEER_PUBLIC_IP = %q, want %q (ipv6 preferred)", env["OVERSEER_PUBLIC_IP"], "2001:db8::1")
		}
	})

	t.Run("preferred IP fallback to ipv6 when no ipv4", func(t *testing.T) {
		o := NewOrchestrator(OrchestratorConfig{
			PreferredIP: "ipv4",
			Logger:      logger,
		})

		setManagerState(o.manager, StateSnapshot{
			PublicIPv6: net.ParseIP("2001:db8::1"),
		})

		env := o.BuildSSHEnv()

		if env["OVERSEER_PUBLIC_IP"] != "2001:db8::1" {
			t.Errorf("OVERSEER_PUBLIC_IP = %q, want %q (fallback to ipv6)", env["OVERSEER_PUBLIC_IP"], "2001:db8::1")
		}
	})

	t.Run("empty state", func(t *testing.T) {
		o := NewOrchestrator(OrchestratorConfig{
			Logger: logger,
		})

		env := o.BuildSSHEnv()

		if len(env) != 0 {
			t.Errorf("expected empty env for empty state, got %d keys: %v", len(env), env)
		}
	})

	t.Run("custom env overrides OVERSEER_ prefix", func(t *testing.T) {
		o := NewOrchestrator(OrchestratorConfig{
			Logger: logger,
		})

		setManagerState(o.manager, StateSnapshot{
			Context: "office",
			Environment: map[string]string{
				"OVERSEER_CONTEXT": "custom-override",
			},
		})

		env := o.BuildSSHEnv()

		// Custom env applied after OVERSEER_ vars, so it wins
		if env["OVERSEER_CONTEXT"] != "custom-override" {
			t.Errorf("OVERSEER_CONTEXT = %q, want %q (custom env should override)", env["OVERSEER_CONTEXT"], "custom-override")
		}
	})
}

// TestOrchestrator_Reload_AppliesNewLocation reproduces the bug where a
// freshly defined location that matches the current public IP was not picked
// up after a config reload because the manager still held a pointer to the
// pre-reload RuleEngine. We drive the manager directly (skipping real probes)
// so the test exercises Orchestrator.Reload without doing network I/O.
func TestOrchestrator_Reload_AppliesNewLocation(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.Level(99)}))

	initialLocations := map[string]Location{
		"old-loc": {
			Name:        "old-loc",
			DisplayName: "Old",
			Conditions:  map[string][]string{"public_ipv4": {"9.9.9.9"}},
		},
	}
	initialRules := []Rule{
		{Name: "old-ctx", DisplayName: "Old", Locations: []string{"old-loc"}},
	}

	o := NewOrchestrator(OrchestratorConfig{
		Rules:     initialRules,
		Locations: initialLocations,
		Logger:    logger,
	})

	// Start only the manager; the full Start() path would launch real
	// TCP/IP probes whose real-world readings would clobber the synthetic
	// public_ipv4 we inject below.
	o.manager.Start()
	defer o.manager.Stop()

	// Prime the sensor cache: online, on public IP 1.2.3.4. Under the
	// initial config no location matches this IP.
	online := true
	o.manager.Readings() <- SensorReading{
		Sensor:    "tcp",
		Timestamp: time.Now(),
		Online:    &online,
	}
	o.manager.Readings() <- SensorReading{
		Sensor:    "public_ipv4",
		Timestamp: time.Now(),
		IP:        net.ParseIP("1.2.3.4"),
	}

	// Wait for both readings to be observed in state.
	deadline := time.Now().Add(2 * time.Second)
	for {
		state := o.GetCurrentState()
		if state.Online && state.PublicIPv4 != nil && state.PublicIPv4.String() == "1.2.3.4" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out priming sensor cache; state=%+v", o.GetCurrentState())
		}
		time.Sleep(10 * time.Millisecond)
	}

	if got := o.GetCurrentState().Location; got == "new-loc" {
		t.Fatalf("pre-reload location should not be new-loc, got %q", got)
	}

	// Simulate the user editing the config: add a location matching the
	// current public IP, along with a context that selects it.
	reloadedLocations := map[string]Location{
		"old-loc": initialLocations["old-loc"],
		"new-loc": {
			Name:        "new-loc",
			DisplayName: "New",
			Conditions:  map[string][]string{"public_ipv4": {"1.2.3.4"}},
		},
	}
	reloadedRules := []Rule{
		{Name: "new-ctx", DisplayName: "New", Locations: []string{"new-loc"}},
		{Name: "old-ctx", DisplayName: "Old", Locations: []string{"old-loc"}},
	}

	// Reload would normally also call TriggerCheck which fires real network
	// probes; we invoke the pure pieces directly to keep the test hermetic.
	// The behavior under test is that the manager picks up the new evaluator.
	o.ruleEngine = NewRuleEngine(reloadedRules, reloadedLocations, nil)
	o.config.Rules = reloadedRules
	o.config.Locations = reloadedLocations
	o.manager.SetRuleEvaluator(o.ruleEngine)
	o.manager.ForceCheck("test_reload")

	deadline = time.Now().Add(2 * time.Second)
	for {
		state := o.GetCurrentState()
		if state.Location == "new-loc" {
			if state.Context != "new-ctx" {
				t.Errorf("expected context=new-ctx, got %q", state.Context)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for new-loc after reload; current location=%q context=%q",
				state.Location, state.Context)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Sleep must forget the probes' stable address: the machine commonly wakes on a
// different network, and a held-over address would otherwise be reported for
// one full check before the hysteresis lets the new one through.
func TestOrchestrator_SleepResetsIPProbeHysteresis(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.Level(99)}))
	o := NewOrchestrator(OrchestratorConfig{Logger: logger})

	o.ipv4Probe.tcp.apply("1.2.3.4")
	o.ipv6Probe.tcp.apply("2001:db8::")

	o.sleepMonitor.markSleep()

	if got := o.ipv4Probe.tcp.apply("5.6.7.8"); got != "5.6.7.8" {
		t.Errorf("expected IPv4 probe to accept a new address right after sleep, got %q", got)
	}
	if got := o.ipv6Probe.tcp.apply("2001:db8:1::"); got != "2001:db8:1::" {
		t.Errorf("expected IPv6 probe to accept a new address right after sleep, got %q", got)
	}
}

func TestOrchestrator_PublicIPv4Settled(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.Level(99)}))
	o := NewOrchestrator(OrchestratorConfig{Logger: logger})

	// Run only the manager; the probes would hit the real network.
	o.manager.Start()
	defer o.manager.Stop()

	if o.PublicIPv4Settled() {
		t.Fatal("expected not settled before any reading")
	}

	reading := SensorReading{Sensor: "public_ipv4", Timestamp: time.Now(), IP: net.ParseIP("1.2.3.4"), Value: "1.2.3.4"}

	o.manager.Readings() <- reading
	waitForReadings(t, o.manager, 1)
	if o.PublicIPv4Settled() {
		t.Error("expected not settled after a single reading")
	}

	o.manager.Readings() <- reading
	waitForReadings(t, o.manager, 2)
	if !o.PublicIPv4Settled() {
		t.Error("expected settled after two consecutive identical readings")
	}
}

func TestOrchestrator_PublicIPv4LastSwitch(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.Level(99)}))
	o := NewOrchestrator(OrchestratorConfig{Logger: logger})

	o.manager.Start()
	defer o.manager.Stop()

	if !o.PublicIPv4LastSwitch().IsZero() {
		t.Fatal("expected no switch before any reading")
	}

	o.manager.Readings() <- SensorReading{Sensor: "public_ipv4", Timestamp: time.Now(), IP: net.ParseIP("1.2.3.4"), Value: "1.2.3.4"}
	waitForReadings(t, o.manager, 1)
	o.manager.Readings() <- SensorReading{Sensor: "public_ipv4", Timestamp: time.Now(), IP: net.ParseIP("5.6.7.8"), Value: "5.6.7.8"}
	waitForSwitch(t, o.manager, false)

	if o.PublicIPv4LastSwitch().IsZero() {
		t.Error("expected the orchestrator to report the manager's last switch")
	}
}

// The public_ip_source setting decides which detection source's address the
// probes report as the public address. TCP is the default because that is the
// address an SSH server sees.
func TestOrchestrator_PublicIPSource(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.Level(99)}))

	t.Run("defaults to tcp", func(t *testing.T) {
		o := NewOrchestrator(OrchestratorConfig{Logger: logger})
		if o.ipv4Probe.preferredSource != SourceTCP || o.ipv6Probe.preferredSource != SourceTCP {
			t.Errorf("expected both probes to prefer tcp, got %q and %q",
				o.ipv4Probe.preferredSource, o.ipv6Probe.preferredSource)
		}
	})

	t.Run("dns when configured", func(t *testing.T) {
		o := NewOrchestrator(OrchestratorConfig{Logger: logger, PublicIPSource: SourceDNS})
		if o.ipv4Probe.preferredSource != SourceDNS || o.ipv6Probe.preferredSource != SourceDNS {
			t.Errorf("expected both probes to prefer dns, got %q and %q",
				o.ipv4Probe.preferredSource, o.ipv6Probe.preferredSource)
		}
	})
}

// The orchestrator gathers both probes' remembered service addresses by
// address family and hands them back, for persistence across restarts.
func TestOrchestrator_HostCacheRoundTrip(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.Level(99)}))
	o := NewOrchestrator(OrchestratorConfig{Logger: logger})

	if got := o.GetHostCache(); len(got) != 0 {
		t.Errorf("expected an empty cache on a fresh orchestrator, got %v", got)
	}

	o.RestoreHostCache(HostCache{
		"ip4": {"ipservice.test": {net.ParseIP("203.0.113.1")}},
		"ip6": {"ipservice.test": {net.ParseIP("2001:db8::1")}},
	})

	got := o.GetHostCache()
	if got["ip4"]["ipservice.test"][0].String() != "203.0.113.1" {
		t.Errorf("expected the IPv4 probe to hold the ip4 entry, got %v", got)
	}
	if got["ip6"]["ipservice.test"][0].String() != "2001:db8::1" {
		t.Errorf("expected the IPv6 probe to hold the ip6 entry, got %v", got)
	}
	if o.ipv4Probe.HostCache()["ipservice.test"][0].String() != "203.0.113.1" {
		t.Error("expected the ip4 entry to land in the IPv4 probe")
	}
}

// A hot reload restores the sensor cache without emitting a transition, so
// nothing else would write the env files or record the written IPv4. The
// tunnel readiness gate reads that record, and a fresh daemon that never
// writes leaves it empty until the network next changes.
func TestOrchestrator_RestoreSensorCache_WritesEnvFiles(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.Level(99)}))

	envPath := filepath.Join(t.TempDir(), "overseer.env")
	writer, err := NewDotenvWriter(envPath)
	if err != nil {
		t.Fatalf("NewDotenvWriter() error: %v", err)
	}

	o := NewOrchestrator(OrchestratorConfig{
		Logger:     logger,
		EnvWriters: []EnvWriter{writer},
	})

	online := true
	o.RestoreSensorCache([]SensorCacheEntry{
		{Sensor: "tcp", Timestamp: time.Now().Format(time.RFC3339Nano), Online: &online},
		{Sensor: "public_ipv4", Timestamp: time.Now().Format(time.RFC3339Nano), IP: "1.2.3.4", Value: "1.2.3.4"},
	})

	if got := o.LastWrittenPublicIPv4(); got != "1.2.3.4" {
		t.Errorf("expected restored IPv4 to be recorded as written, got %q", got)
	}

	content, err := os.ReadFile(envPath)
	if err != nil {
		t.Fatalf("expected env file to be written on restore: %v", err)
	}
	if !strings.Contains(string(content), `OVERSEER_PUBLIC_IPV4="1.2.3.4"`) {
		t.Errorf("expected env file to carry the restored IPv4, got:\n%s", content)
	}
}

// Without env writers there is nothing to write, and a restore must not
// pretend otherwise.
func TestOrchestrator_RestoreSensorCache_NoEnvWriters(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.Level(99)}))

	o := NewOrchestrator(OrchestratorConfig{Logger: logger})
	o.RestoreSensorCache([]SensorCacheEntry{
		{Sensor: "public_ipv4", Timestamp: time.Now().Format(time.RFC3339Nano), IP: "1.2.3.4", Value: "1.2.3.4"},
	})

	if got := o.LastWrittenPublicIPv4(); got != "" {
		t.Errorf("expected no written IPv4 without env writers, got %q", got)
	}
}
