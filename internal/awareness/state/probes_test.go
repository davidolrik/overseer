package state

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

func TestEnvProbe_Check_ReadsSetEnvVar(t *testing.T) {
	// Set a test env var
	testVar := "TEST_ENV_PROBE_VAR"
	testValue := "test-value-123"
	os.Setenv(testVar, testValue)
	defer os.Unsetenv(testVar)

	probe := NewEnvProbe(testVar)

	if probe.Name() != "env:"+testVar {
		t.Errorf("expected name %q, got %q", "env:"+testVar, probe.Name())
	}

	reading := probe.Check(context.Background())

	if reading.Sensor != "env:"+testVar {
		t.Errorf("expected sensor %q, got %q", "env:"+testVar, reading.Sensor)
	}

	if reading.Value != testValue {
		t.Errorf("expected value %q, got %q", testValue, reading.Value)
	}

	if reading.Timestamp.IsZero() {
		t.Error("expected non-zero timestamp")
	}
}

func TestEnvProbe_Check_ReturnsEmptyForUnsetVar(t *testing.T) {
	// Use a var name that definitely doesn't exist
	testVar := "OVERSEER_TEST_NONEXISTENT_VAR_12345"
	os.Unsetenv(testVar)

	probe := NewEnvProbe(testVar)
	reading := probe.Check(context.Background())

	if reading.Value != "" {
		t.Errorf("expected empty value for unset var, got %q", reading.Value)
	}

	if reading.Sensor != "env:"+testVar {
		t.Errorf("expected sensor %q, got %q", "env:"+testVar, reading.Sensor)
	}
}

func TestCollectEnvSensors_FromRuleConditions(t *testing.T) {
	rules := []Rule{
		{
			Name: "test-rule",
			Condition: NewAllCondition(
				NewSensorCondition("env:SSH_CONNECTION", "*"),
				NewSensorCondition("public_ipv4", "1.2.3.4"),
			),
		},
	}
	locations := map[string]Location{}

	envVars := CollectEnvSensors(rules, locations)

	if len(envVars) != 1 {
		t.Fatalf("expected 1 env var, got %d", len(envVars))
	}

	if envVars[0] != "SSH_CONNECTION" {
		t.Errorf("expected SSH_CONNECTION, got %s", envVars[0])
	}
}

func TestCollectEnvSensors_FromLocationConditions(t *testing.T) {
	rules := []Rule{}
	locations := map[string]Location{
		"remote": {
			Name: "remote",
			Condition: NewSensorCondition("env:SSH_TTY", "*"),
		},
	}

	envVars := CollectEnvSensors(rules, locations)

	if len(envVars) != 1 {
		t.Fatalf("expected 1 env var, got %d", len(envVars))
	}

	if envVars[0] != "SSH_TTY" {
		t.Errorf("expected SSH_TTY, got %s", envVars[0])
	}
}

func TestCollectEnvSensors_FromConditionsMap(t *testing.T) {
	rules := []Rule{
		{
			Name: "test-rule",
			Conditions: map[string][]string{
				"env:DISPLAY": {"*"},
			},
		},
	}
	locations := map[string]Location{}

	envVars := CollectEnvSensors(rules, locations)

	if len(envVars) != 1 {
		t.Fatalf("expected 1 env var, got %d", len(envVars))
	}

	if envVars[0] != "DISPLAY" {
		t.Errorf("expected DISPLAY, got %s", envVars[0])
	}
}

func TestCollectEnvSensors_MultipleEnvVars(t *testing.T) {
	rules := []Rule{
		{
			Name: "rule1",
			Condition: NewSensorCondition("env:VAR1", "*"),
		},
	}
	locations := map[string]Location{
		"loc1": {
			Name: "loc1",
			Condition: NewAllCondition(
				NewSensorCondition("env:VAR2", "*"),
				NewSensorCondition("env:VAR3", "value"),
			),
		},
	}

	envVars := CollectEnvSensors(rules, locations)

	if len(envVars) != 3 {
		t.Fatalf("expected 3 env vars, got %d", len(envVars))
	}

	// Check all three are present (order not guaranteed)
	found := make(map[string]bool)
	for _, v := range envVars {
		found[v] = true
	}

	for _, expected := range []string{"VAR1", "VAR2", "VAR3"} {
		if !found[expected] {
			t.Errorf("expected to find %s in env vars", expected)
		}
	}
}

func TestCollectEnvSensors_NoEnvConditions(t *testing.T) {
	rules := []Rule{
		{
			Name: "test-rule",
			Condition: NewSensorCondition("public_ipv4", "1.2.3.4"),
		},
	}
	locations := map[string]Location{}

	envVars := CollectEnvSensors(rules, locations)

	if len(envVars) != 0 {
		t.Errorf("expected 0 env vars, got %d", len(envVars))
	}
}

func TestCollectEnvSensors_Deduplication(t *testing.T) {
	rules := []Rule{
		{
			Name: "rule1",
			Condition: NewSensorCondition("env:SAME_VAR", "*"),
		},
		{
			Name: "rule2",
			Condition: NewSensorCondition("env:SAME_VAR", "specific"),
		},
	}
	locations := map[string]Location{}

	envVars := CollectEnvSensors(rules, locations)

	if len(envVars) != 1 {
		t.Errorf("expected 1 unique env var, got %d", len(envVars))
	}
}

func TestDefaultTCPTargets(t *testing.T) {
	targets := DefaultTCPTargets()

	if len(targets) == 0 {
		t.Fatal("expected non-empty default TCP targets")
	}

	// Should include both IPv4 and IPv6 targets
	hasIPv4 := false
	hasIPv6 := false
	for _, target := range targets {
		if target.Network == "tcp4" {
			hasIPv4 = true
		}
		if target.Network == "tcp6" {
			hasIPv6 = true
		}
		// Every target should have host, port, and network
		if target.Host == "" {
			t.Error("target has empty Host")
		}
		if target.Port == "" {
			t.Error("target has empty Port")
		}
		if target.Network == "" {
			t.Error("target has empty Network")
		}
	}

	if !hasIPv4 {
		t.Error("expected at least one tcp4 target")
	}
	if !hasIPv6 {
		t.Error("expected at least one tcp6 target")
	}
}

func TestNewTCPProbe(t *testing.T) {
	t.Run("with nil logger", func(t *testing.T) {
		probe := NewTCPProbe(nil, nil)
		if probe == nil {
			t.Fatal("expected non-nil probe")
		}
		if probe.Name() != "tcp" {
			t.Errorf("expected name='tcp', got %q", probe.Name())
		}
		if len(probe.targets) == 0 {
			t.Error("expected default targets to be populated")
		}
	})

	t.Run("with logger and sleep monitor", func(t *testing.T) {
		logger := slog.Default()
		sm := NewSleepMonitor(logger, nil, nil)
		probe := NewTCPProbe(logger, sm)
		if probe.sleepMonitor != sm {
			t.Error("expected sleep monitor to be set")
		}
	})
}

func TestNewIPv4Probe(t *testing.T) {
	probe := NewIPv4Probe(nil)
	if probe == nil {
		t.Fatal("expected non-nil probe")
	}
	if probe.Name() != "public_ipv4" {
		t.Errorf("expected name='public_ipv4', got %q", probe.Name())
	}
	if probe.network != "udp4" {
		t.Errorf("expected network='udp4', got %q", probe.network)
	}
	if probe.offlineIP != "169.254.0.0" {
		t.Errorf("expected offlineIP='169.254.0.0', got %q", probe.offlineIP)
	}
	if len(probe.httpURLs) == 0 {
		t.Error("expected HTTP URLs to be populated")
	}
	if len(probe.resolvers) == 0 {
		t.Error("expected DNS resolvers to be populated")
	}
	if probe.prefixBits != 0 {
		t.Errorf("expected prefixBits=0 for IPv4, got %d", probe.prefixBits)
	}
}

func TestNewIPv6Probe(t *testing.T) {
	probe := NewIPv6Probe(nil)
	if probe == nil {
		t.Fatal("expected non-nil probe")
	}
	if probe.Name() != "public_ipv6" {
		t.Errorf("expected name='public_ipv6', got %q", probe.Name())
	}
	if probe.network != "udp6" {
		t.Errorf("expected network='udp6', got %q", probe.network)
	}
	if probe.offlineIP != "fe80::" {
		t.Errorf("expected offlineIP='fe80::', got %q", probe.offlineIP)
	}
	if probe.prefixBits != 64 {
		t.Errorf("expected prefixBits=64 for IPv6, got %d", probe.prefixBits)
	}
}

func TestIPProbe_normalizeToPrefix(t *testing.T) {
	t.Run("IPv6 with /64 prefix", func(t *testing.T) {
		probe := NewIPv6Probe(nil)
		result := probe.normalizeToPrefix("2a05:f6c3:dd4d:0:1234:5678:9abc:def0")
		// Should strip the host part and keep only the /64 prefix
		if result != "2a05:f6c3:dd4d::" {
			t.Errorf("expected '2a05:f6c3:dd4d::', got %q", result)
		}
	})

	t.Run("IPv4 with no prefix configured", func(t *testing.T) {
		probe := NewIPv4Probe(nil)
		// prefixBits is 0 for IPv4 probe, so it should return the IP unchanged
		result := probe.normalizeToPrefix("1.2.3.4")
		if result != "1.2.3.4" {
			t.Errorf("expected '1.2.3.4' (unchanged), got %q", result)
		}
	})

	t.Run("invalid IP returned as-is", func(t *testing.T) {
		probe := NewIPv6Probe(nil)
		result := probe.normalizeToPrefix("not-an-ip")
		if result != "not-an-ip" {
			t.Errorf("expected 'not-an-ip' (unchanged), got %q", result)
		}
	})

	t.Run("IPv6 loopback", func(t *testing.T) {
		probe := NewIPv6Probe(nil)
		result := probe.normalizeToPrefix("::1")
		if result != "::" {
			t.Errorf("expected '::', got %q", result)
		}
	})
}

func TestAddressTracker_apply(t *testing.T) {
	t.Run("first IP accepted immediately", func(t *testing.T) {
		probe := NewIPv4Probe(nil)
		result := probe.tcp.apply("1.2.3.4")
		if result != "1.2.3.4" {
			t.Errorf("expected '1.2.3.4', got %q", result)
		}
	})

	t.Run("same IP returns stable", func(t *testing.T) {
		probe := NewIPv4Probe(nil)
		probe.tcp.apply("1.2.3.4") // Set stable
		result := probe.tcp.apply("1.2.3.4")
		if result != "1.2.3.4" {
			t.Errorf("expected '1.2.3.4', got %q", result)
		}
	})

	t.Run("single different reading returns old stable", func(t *testing.T) {
		probe := NewIPv4Probe(nil)
		probe.tcp.apply("1.2.3.4") // Set stable
		result := probe.tcp.apply("5.6.7.8")
		if result != "1.2.3.4" {
			t.Errorf("expected '1.2.3.4' (old stable), got %q", result)
		}
	})

	t.Run("consecutive identical readings trigger change", func(t *testing.T) {
		probe := NewIPv4Probe(nil)
		probe.tcp.apply("1.2.3.4") // Set stable

		// stabilityCount for IPv4 is 2, so we need 2 consecutive readings
		probe.tcp.apply("5.6.7.8") // pending count = 1
		result := probe.tcp.apply("5.6.7.8") // pending count = 2 -> accept
		if result != "5.6.7.8" {
			t.Errorf("expected '5.6.7.8' after hysteresis threshold, got %q", result)
		}
	})

	t.Run("alternating IPs never reach threshold", func(t *testing.T) {
		probe := NewIPv4Probe(nil)
		probe.tcp.apply("1.2.3.4") // Set stable

		// Alternate between two IPs - neither should reach threshold
		for i := 0; i < 10; i++ {
			probe.tcp.apply("5.6.7.8")
			result := probe.tcp.apply("9.0.0.1")
			if result != "1.2.3.4" {
				t.Errorf("iteration %d: expected '1.2.3.4' (stable), got %q", i, result)
			}
		}
	})

	t.Run("lost detection is held once, then accepted", func(t *testing.T) {
		probe := NewIPv4Probe(nil)
		probe.tcp.apply("1.2.3.4") // Set stable

		if result := probe.tcp.apply(""); result != "1.2.3.4" {
			t.Errorf("expected '1.2.3.4' held through one failed check, got %q", result)
		}
		if result := probe.tcp.apply(""); result != "" {
			t.Errorf("expected '' after two failed checks, got %q", result)
		}
	})

	t.Run("Reset accepts the next address immediately", func(t *testing.T) {
		probe := NewIPv4Probe(nil)
		probe.tcp.apply("1.2.3.4") // Set stable
		probe.Reset()
		if result := probe.tcp.apply("5.6.7.8"); result != "5.6.7.8" {
			t.Errorf("expected '5.6.7.8' right after Reset, got %q", result)
		}
	})

	t.Run("IPv6 requires higher stability count", func(t *testing.T) {
		probe := NewIPv6Probe(nil)
		probe.tcp.apply("2001:db8::1") // Set stable

		// stabilityCount for IPv6 is 4
		probe.tcp.apply("2001:db8::2") // count 1
		probe.tcp.apply("2001:db8::2") // count 2
		result := probe.tcp.apply("2001:db8::2") // count 3
		if result != "2001:db8::1" {
			t.Errorf("expected '2001:db8::1' (not enough readings), got %q", result)
		}

		result = probe.tcp.apply("2001:db8::2") // count 4 -> accept
		if result != "2001:db8::2" {
			t.Errorf("expected '2001:db8::2' after threshold, got %q", result)
		}
	})
}

func TestNewLocalIPv4Probe(t *testing.T) {
	probe := NewLocalIPv4Probe(nil)
	if probe == nil {
		t.Fatal("expected non-nil probe")
	}
	if probe.Name() != "local_ipv4" {
		t.Errorf("expected name='local_ipv4', got %q", probe.Name())
	}
	if probe.network != "udp4" {
		t.Errorf("expected network='udp4', got %q", probe.network)
	}
}

func TestNewLocalIPv6Probe(t *testing.T) {
	probe := NewLocalIPv6Probe(nil)
	if probe == nil {
		t.Fatal("expected non-nil probe")
	}
	if probe.Name() != "local_ipv6" {
		t.Errorf("expected name='local_ipv6', got %q", probe.Name())
	}
	if probe.network != "udp6" {
		t.Errorf("expected network='udp6', got %q", probe.network)
	}
}

func TestEnvProbe_Start_IsNoop(t *testing.T) {
	probe := NewEnvProbe("TEST")
	// Start should not panic or block
	output := make(chan SensorReading, 1)
	probe.Start(context.Background(), output)

	// No reading should be emitted
	if len(output) != 0 {
		t.Error("expected no output from Start()")
	}
}

func TestDefaultIPv4HTTPURLs(t *testing.T) {
	urls := DefaultIPv4HTTPURLs()
	if len(urls) == 0 {
		t.Fatal("expected non-empty IPv4 HTTP URLs")
	}
	for _, url := range urls {
		if url == "" {
			t.Error("URL should not be empty")
		}
	}
}

func TestDefaultIPv6HTTPURLs(t *testing.T) {
	urls := DefaultIPv6HTTPURLs()
	if len(urls) == 0 {
		t.Fatal("expected non-empty IPv6 HTTP URLs")
	}
}

func TestDefaultIPv4Resolvers(t *testing.T) {
	resolvers := DefaultIPv4Resolvers()
	if len(resolvers) == 0 {
		t.Fatal("expected non-empty IPv4 resolvers")
	}
	for _, r := range resolvers {
		if r.ResolverAddr == "" {
			t.Error("resolver addr should not be empty")
		}
		if r.Hostname == "" {
			t.Error("hostname should not be empty")
		}
		if r.QueryType == "" {
			t.Error("query type should not be empty")
		}
	}
}

func TestDefaultIPv6Resolvers(t *testing.T) {
	resolvers := DefaultIPv6Resolvers()
	if len(resolvers) == 0 {
		t.Fatal("expected non-empty IPv6 resolvers")
	}
}

func TestNetworkMonitorProbe_Check_ReturnsEmptyReading(t *testing.T) {
	probe := NewNetworkMonitorProbe(nil, nil, nil, nil, nil)
	if probe.Name() != "network_monitor" {
		t.Errorf("expected name='network_monitor', got %q", probe.Name())
	}

	reading := probe.Check(context.Background())
	if reading.Sensor != "network_monitor" {
		t.Errorf("expected sensor='network_monitor', got %q", reading.Sensor)
	}
	if reading.Timestamp.IsZero() {
		t.Error("expected non-zero timestamp")
	}
}

// ipService starts a stub "what's my IP" HTTP service that answers every
// request with body and status after an optional delay. Returns its URL.
func ipService(t *testing.T, body string, status int, delay time.Duration) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if delay > 0 {
			select {
			case <-time.After(delay):
			case <-r.Context().Done():
				return
			}
		}
		w.WriteHeader(status)
		fmt.Fprintln(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// httpOnlyIPv4Probe returns an IPv4 probe that only consults the given HTTP
// services, with no DNS fallback, so tests control every answer it sees.
func httpOnlyIPv4Probe(urls ...string) *IPProbe {
	probe := NewIPv4Probe(nil)
	probe.httpURLs = urls
	probe.resolvers = nil
	return probe
}

func TestIPProbe_checkHTTP_Consensus(t *testing.T) {
	t.Run("unanimous answer is returned", func(t *testing.T) {
		probe := httpOnlyIPv4Probe(
			ipService(t, "1.2.3.4", http.StatusOK, 0),
			ipService(t, "1.2.3.4", http.StatusOK, 0),
			ipService(t, "1.2.3.4", http.StatusOK, 0),
		)
		if got := probe.checkHTTP(context.Background()); got != "1.2.3.4" {
			t.Errorf("expected '1.2.3.4', got %q", got)
		}
	})

	t.Run("majority wins over minority", func(t *testing.T) {
		probe := httpOnlyIPv4Probe(
			ipService(t, "5.6.7.8", http.StatusOK, 0),
			ipService(t, "1.2.3.4", http.StatusOK, 0),
			ipService(t, "5.6.7.8", http.StatusOK, 0),
			ipService(t, "1.2.3.4", http.StatusOK, 0),
			ipService(t, "1.2.3.4", http.StatusOK, 0),
		)
		if got := probe.checkHTTP(context.Background()); got != "1.2.3.4" {
			t.Errorf("expected majority '1.2.3.4', got %q", got)
		}
	})

	t.Run("split vote is unstable and returns nothing", func(t *testing.T) {
		probe := httpOnlyIPv4Probe(
			ipService(t, "1.2.3.4", http.StatusOK, 0),
			ipService(t, "5.6.7.8", http.StatusOK, 0),
			ipService(t, "1.2.3.4", http.StatusOK, 0),
			ipService(t, "5.6.7.8", http.StatusOK, 0),
			ipService(t, "", http.StatusInternalServerError, 0),
		)
		if got := probe.checkHTTP(context.Background()); got != "" {
			t.Errorf("expected no answer on a split vote, got %q", got)
		}
	})

	t.Run("single answer is not enough", func(t *testing.T) {
		probe := httpOnlyIPv4Probe(
			ipService(t, "1.2.3.4", http.StatusOK, 0),
			ipService(t, "", http.StatusInternalServerError, 0),
			ipService(t, "", http.StatusInternalServerError, 0),
		)
		if got := probe.checkHTTP(context.Background()); got != "" {
			t.Errorf("expected no answer from a single service, got %q", got)
		}
	})

	t.Run("two agreeing replies with the rest failed is not enough", func(t *testing.T) {
		probe := httpOnlyIPv4Probe(
			ipService(t, "5.6.7.8", http.StatusOK, 0),
			ipService(t, "5.6.7.8", http.StatusOK, 0),
			ipService(t, "", http.StatusInternalServerError, 0),
			ipService(t, "", http.StatusInternalServerError, 0),
			ipService(t, "", http.StatusInternalServerError, 0),
		)
		if got := probe.checkHTTP(context.Background()); got != "" {
			t.Errorf("expected no answer from two of five services, got %q", got)
		}
	})

	t.Run("two of three valid replies is not enough", func(t *testing.T) {
		probe := httpOnlyIPv4Probe(
			ipService(t, "5.6.7.8", http.StatusOK, 0),
			ipService(t, "1.2.3.4", http.StatusOK, 0),
			ipService(t, "5.6.7.8", http.StatusOK, 0),
			ipService(t, "", http.StatusInternalServerError, 0),
			ipService(t, "", http.StatusInternalServerError, 0),
		)
		if got := probe.checkHTTP(context.Background()); got != "" {
			t.Errorf("expected no answer when only two of five services agree, got %q", got)
		}
	})

	t.Run("absolute majority returns before slow services answer", func(t *testing.T) {
		probe := httpOnlyIPv4Probe(
			ipService(t, "1.2.3.4", http.StatusOK, 0),
			ipService(t, "1.2.3.4", http.StatusOK, 0),
			ipService(t, "1.2.3.4", http.StatusOK, 0),
			ipService(t, "5.6.7.8", http.StatusOK, 3*time.Second),
			ipService(t, "5.6.7.8", http.StatusOK, 3*time.Second),
		)
		start := time.Now()
		got := probe.checkHTTP(context.Background())
		if got != "1.2.3.4" {
			t.Errorf("expected '1.2.3.4', got %q", got)
		}
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Errorf("expected early return once 3 of 5 agreed, took %v", elapsed)
		}
	})
}

func TestIPProbe_Check_Hysteresis(t *testing.T) {
	services := func(t *testing.T, ip string) []string {
		return []string{
			ipService(t, ip, http.StatusOK, 0),
			ipService(t, ip, http.StatusOK, 0),
			ipService(t, ip, http.StatusOK, 0),
		}
	}
	failing := func(t *testing.T) []string {
		return []string{
			ipService(t, "", http.StatusInternalServerError, 0),
			ipService(t, "", http.StatusInternalServerError, 0),
		}
	}
	check := func(probe *IPProbe) string {
		return probe.Check(context.Background()).Value
	}

	t.Run("first address is accepted immediately", func(t *testing.T) {
		probe := httpOnlyIPv4Probe(services(t, "1.2.3.4")...)
		if got := check(probe); got != "1.2.3.4" {
			t.Errorf("expected '1.2.3.4', got %q", got)
		}
	})

	t.Run("address change needs two consecutive checks", func(t *testing.T) {
		probe := httpOnlyIPv4Probe(services(t, "1.2.3.4")...)
		check(probe)

		probe.httpURLs = services(t, "5.6.7.8")
		if got := check(probe); got != "1.2.3.4" {
			t.Errorf("expected '1.2.3.4' held through the first differing check, got %q", got)
		}
		if got := check(probe); got != "5.6.7.8" {
			t.Errorf("expected '5.6.7.8' after two consecutive checks, got %q", got)
		}
	})

	t.Run("HTTP results refresh the stable address so a fallback cannot resurrect an old one", func(t *testing.T) {
		probe := httpOnlyIPv4Probe(services(t, "5.6.7.8")...)
		probe.tcp.apply("9.9.9.9") // ancient address learned long ago
		check(probe)
		if got := check(probe); got != "5.6.7.8" {
			t.Fatalf("expected '5.6.7.8' as the stable address, got %q", got)
		}

		// HTTP detection breaks and there is no DNS fallback either.
		probe.httpURLs = failing(t)
		if got := check(probe); got != "5.6.7.8" {
			t.Errorf("expected the current address '5.6.7.8' held through one failed check, got %q", got)
		}
		if got := check(probe); got != "169.254.0.0" {
			t.Errorf("expected offline address after two failed checks, got %q", got)
		}
	})
}

// sourceProbe returns an IPv4 probe whose two detection sources are stubs
// under the test's control, and whose clock is a controllable instant.
func sourceProbe(tcp, dns func() string) (*IPProbe, *time.Time) {
	probe := NewIPv4Probe(nil)
	probe.tcpSource = func(context.Context) string { return tcp() }
	probe.dnsSource = func(context.Context) string { return dns() }
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	probe.now = func() time.Time { return now }
	return probe, &now
}

func constant(ip string) func() string { return func() string { return ip } }

func TestAddressTracker_switchedWithin(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	tracker := addressTracker{stabilityCount: 2, now: func() time.Time { return now }}
	twice := func(ip string) {
		tracker.apply(ip)
		tracker.apply(ip)
	}

	twice("1.2.3.4")
	if tracker.switchedWithin(time.Minute) {
		t.Error("the first address is not a switch")
	}

	twice("")
	twice("5.6.7.8")
	if tracker.switchedWithin(time.Minute) {
		t.Error("an address learned after a loss is not a switch")
	}

	twice("9.9.9.9")
	if !tracker.switchedWithin(time.Minute) {
		t.Error("a change straight from one address to another is a switch")
	}

	now = now.Add(2 * time.Minute)
	if tracker.switchedWithin(time.Minute) {
		t.Error("a switch two minutes ago is outside a one minute window")
	}
}

func TestIPProbe_Check_ProbesSourcesInParallel(t *testing.T) {
	slow := func(ip string) func() string {
		return func() string {
			time.Sleep(1500 * time.Millisecond)
			return ip
		}
	}
	probe, _ := sourceProbe(slow("1.2.3.4"), slow("1.2.3.4"))

	start := time.Now()
	if got := probe.Check(context.Background()).Value; got != "1.2.3.4" {
		t.Errorf("expected '1.2.3.4', got %q", got)
	}
	if elapsed := time.Since(start); elapsed > 2500*time.Millisecond {
		t.Errorf("expected both sources to run concurrently, took %v", elapsed)
	}
}

func TestIPProbe_CheckAll_ReportsEverySource(t *testing.T) {
	probe, _ := sourceProbe(constant("1.2.3.4"), constant("5.6.7.8"))

	readings := probe.CheckAll(context.Background())
	got := map[string]string{}
	for _, r := range readings {
		got[r.Sensor] = r.Value
	}

	want := map[string]string{
		"public_ipv4":     "1.2.3.4",
		"public_ipv4_tcp": "1.2.3.4",
		"public_ipv4_dns": "5.6.7.8",
	}
	for sensor, ip := range want {
		if got[sensor] != ip {
			t.Errorf("sensor %s: expected %q, got %q", sensor, ip, got[sensor])
		}
	}
	if len(readings) != len(want) {
		t.Errorf("expected %d readings, got %d", len(want), len(readings))
	}

	t.Run("a dark source reports the offline address", func(t *testing.T) {
		probe, _ := sourceProbe(constant("1.2.3.4"), constant(""))
		for _, r := range probe.CheckAll(context.Background()) {
			if r.Sensor == "public_ipv4_dns" && r.Value != "169.254.0.0" {
				t.Errorf("expected offline address for the dark DNS source, got %q", r.Value)
			}
		}
	})

	t.Run("IPv6 sources are named after the IPv6 sensor", func(t *testing.T) {
		probe := NewIPv6Probe(nil)
		probe.tcpSource = func(context.Context) string { return "2001:db8::1" }
		probe.dnsSource = func(context.Context) string { return "2001:db8:1::1" }
		got := map[string]string{}
		for _, r := range probe.CheckAll(context.Background()) {
			got[r.Sensor] = r.Value
		}
		if got["public_ipv6_tcp"] != "2001:db8::" || got["public_ipv6_dns"] != "2001:db8:1::" {
			t.Errorf("expected prefix-normalized per-source IPv6 readings, got %v", got)
		}
	})
}

func TestIPProbe_Check_SourcePreference(t *testing.T) {
	check := func(probe *IPProbe) string {
		return probe.Check(context.Background()).Value
	}

	t.Run("TCP wins by default when the sources disagree", func(t *testing.T) {
		probe, _ := sourceProbe(constant("1.2.3.4"), constant("5.6.7.8"))
		if got := check(probe); got != "1.2.3.4" {
			t.Errorf("expected the TCP address '1.2.3.4', got %q", got)
		}
	})

	t.Run("DNS wins when configured as the preferred source", func(t *testing.T) {
		probe, _ := sourceProbe(constant("1.2.3.4"), constant("5.6.7.8"))
		probe.SetPreferredSource(SourceDNS)
		if got := check(probe); got != "5.6.7.8" {
			t.Errorf("expected the DNS address '5.6.7.8', got %q", got)
		}
	})

	t.Run("the other source fills in while the preferred one is dark", func(t *testing.T) {
		probe, _ := sourceProbe(constant(""), constant("5.6.7.8"))
		if got := check(probe); got != "5.6.7.8" {
			t.Errorf("expected the DNS address to fill in, got %q", got)
		}
	})

	t.Run("no fill-in once the sources have been seen disagreeing", func(t *testing.T) {
		tcp := "1.2.3.4"
		probe, _ := sourceProbe(func() string { return tcp }, constant("5.6.7.8"))
		check(probe)

		tcp = ""
		if got := check(probe); got != "1.2.3.4" {
			t.Errorf("expected the TCP address held through one dark check, got %q", got)
		}
		if got := check(probe); got != "169.254.0.0" {
			t.Errorf("expected unknown rather than the disagreeing DNS address, got %q", got)
		}
	})

	t.Run("fill-in returns once the sources agree again", func(t *testing.T) {
		tcp := "1.2.3.4"
		probe, _ := sourceProbe(func() string { return tcp }, constant("5.6.7.8"))
		check(probe) // disagreement recorded

		tcp = "5.6.7.8"
		check(probe)
		check(probe) // hysteresis accepts the change; sources now agree

		tcp = ""
		check(probe) // held
		if got := check(probe); got != "5.6.7.8" {
			t.Errorf("expected the agreeing DNS address to fill in, got %q", got)
		}
	})

	t.Run("Reset forgets a recorded disagreement", func(t *testing.T) {
		tcp := "1.2.3.4"
		probe, _ := sourceProbe(func() string { return tcp }, constant("5.6.7.8"))
		check(probe)
		probe.Reset()

		tcp = ""
		if got := check(probe); got != "5.6.7.8" {
			t.Errorf("expected fill-in after Reset, got %q", got)
		}
	})

	t.Run("a source that just switched addresses does not fill in", func(t *testing.T) {
		dns := "5.6.7.8"
		probe, now := sourceProbe(constant(""), func() string { return dns })
		check(probe)
		check(probe)

		dns = "9.9.9.9"
		check(probe) // pending
		if got := check(probe); got != "169.254.0.0" {
			t.Errorf("expected unknown right after the DNS pool switched, got %q", got)
		}

		*now = now.Add(fillInQuietPeriod + time.Second)
		if got := check(probe); got != "9.9.9.9" {
			t.Errorf("expected fill-in once the switch is old news, got %q", got)
		}
	})
}

// Both detection sources use the same vote: an address must be backed by an
// absolute majority of all voters, not merely of the replies that arrived.
func TestIPProbe_collectMajority(t *testing.T) {
	probe := NewIPv4Probe(nil)
	collect := func(total int, replies ...string) string {
		results := make(chan string, len(replies))
		for _, r := range replies {
			results <- r
		}
		return probe.collectMajority(context.Background(), "test", results, total)
	}

	if got := collect(4, "1.2.3.4", "1.2.3.4", "1.2.3.4", "5.6.7.8"); got != "1.2.3.4" {
		t.Errorf("three of four is a majority, got %q", got)
	}
	if got := collect(4, "1.2.3.4", "1.2.3.4", "5.6.7.8", "5.6.7.8"); got != "" {
		t.Errorf("two of four is a split vote, got %q", got)
	}
	if got := collect(4, "1.2.3.4", "1.2.3.4", "", ""); got != "" {
		t.Errorf("two of four with the rest failed is not a majority, got %q", got)
	}
	if got := collect(4, "1.2.3.4", "", "", ""); got != "" {
		t.Errorf("a lone answer is not a majority, got %q", got)
	}

	t.Run("returns as soon as the majority is in", func(t *testing.T) {
		results := make(chan string, 4)
		results <- "1.2.3.4"
		results <- "1.2.3.4"
		results <- "1.2.3.4"
		start := time.Now()
		if got := probe.collectMajority(context.Background(), "test", results, 4); got != "1.2.3.4" {
			t.Errorf("expected '1.2.3.4', got %q", got)
		}
		if time.Since(start) > time.Second {
			t.Error("expected an early return without waiting for the fourth voter")
		}
	})

	t.Run("gives up when the context ends", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if got := probe.collectMajority(ctx, "test", make(chan string), 4); got != "" {
			t.Errorf("expected no answer from a cancelled collection, got %q", got)
		}
	})
}

// The HTTP services are reached by hostname, which needs the system resolver.
// On a network that is still coming up the resolver is often the last thing
// to work, so the probe remembers each hostname's addresses and falls back to
// them when a lookup fails or stalls.
func TestIPProbe_resolveHost(t *testing.T) {
	addr := func(ip string) []net.IP { return []net.IP{net.ParseIP(ip)} }

	t.Run("a literal address needs no lookup", func(t *testing.T) {
		probe := NewIPv4Probe(nil)
		probe.lookupHost = func(context.Context, string, string) ([]net.IP, error) {
			t.Fatal("lookup must not be called for a literal address")
			return nil, nil
		}
		ips, err := probe.resolveHost(context.Background(), "203.0.113.1")
		if err != nil || len(ips) != 1 || ips[0].String() != "203.0.113.1" {
			t.Errorf("expected the literal address back, got %v, %v", ips, err)
		}
	})

	t.Run("a successful lookup is remembered", func(t *testing.T) {
		probe := NewIPv4Probe(nil)
		probe.lookupHost = func(context.Context, string, string) ([]net.IP, error) { return addr("203.0.113.1"), nil }
		if _, err := probe.resolveHost(context.Background(), "ipservice.test"); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		probe.lookupHost = func(context.Context, string, string) ([]net.IP, error) { return nil, errors.New("no resolver") }
		ips, err := probe.resolveHost(context.Background(), "ipservice.test")
		if err != nil || len(ips) != 1 || ips[0].String() != "203.0.113.1" {
			t.Errorf("expected the remembered address, got %v, %v", ips, err)
		}
	})

	t.Run("a failed lookup with nothing remembered is an error", func(t *testing.T) {
		probe := NewIPv4Probe(nil)
		probe.lookupHost = func(context.Context, string, string) ([]net.IP, error) { return nil, errors.New("no resolver") }
		if _, err := probe.resolveHost(context.Background(), "ipservice.test"); err == nil {
			t.Error("expected an error")
		}
	})

	t.Run("a stalled lookup gives way to the remembered address", func(t *testing.T) {
		probe := NewIPv4Probe(nil)
		probe.lookupHost = func(context.Context, string, string) ([]net.IP, error) { return addr("203.0.113.1"), nil }
		probe.resolveHost(context.Background(), "ipservice.test")

		probe.lookupHost = func(ctx context.Context, _, _ string) ([]net.IP, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		start := time.Now()
		ips, err := probe.resolveHost(context.Background(), "ipservice.test")
		if err != nil || len(ips) != 1 || ips[0].String() != "203.0.113.1" {
			t.Errorf("expected the remembered address, got %v, %v", ips, err)
		}
		if elapsed := time.Since(start); elapsed > hostResolveTimeout+time.Second {
			t.Errorf("expected the lookup to be cut off after %v, took %v", hostResolveTimeout, elapsed)
		}
	})

	t.Run("a fresh answer replaces the remembered one", func(t *testing.T) {
		probe := NewIPv4Probe(nil)
		probe.lookupHost = func(context.Context, string, string) ([]net.IP, error) { return addr("203.0.113.1"), nil }
		probe.resolveHost(context.Background(), "ipservice.test")
		probe.lookupHost = func(context.Context, string, string) ([]net.IP, error) { return addr("203.0.113.2"), nil }
		probe.resolveHost(context.Background(), "ipservice.test")

		probe.lookupHost = func(context.Context, string, string) ([]net.IP, error) { return nil, errors.New("no resolver") }
		ips, _ := probe.resolveHost(context.Background(), "ipservice.test")
		if len(ips) != 1 || ips[0].String() != "203.0.113.2" {
			t.Errorf("expected the newer address, got %v", ips)
		}
	})

	t.Run("lookups ask for the probe's address family", func(t *testing.T) {
		probe := NewIPv6Probe(nil)
		var asked string
		probe.lookupHost = func(_ context.Context, network, _ string) ([]net.IP, error) {
			asked = network
			return addr("2001:db8::1"), nil
		}
		probe.resolveHost(context.Background(), "ipservice.test")
		if asked != "ip6" {
			t.Errorf("expected an ip6 lookup for the IPv6 probe, got %q", asked)
		}
	})
}

// End to end: with the system resolver dead, checkHTTP still reaches services
// whose addresses it remembers.
func TestIPProbe_checkHTTP_UsesRememberedAddresses(t *testing.T) {
	// Services on 127.0.0.1, addressed by a hostname only our lookup knows.
	byHostname := func(url string) string {
		return strings.Replace(url, "127.0.0.1", "ipservice.test", 1)
	}
	probe := httpOnlyIPv4Probe(
		byHostname(ipService(t, "1.2.3.4", http.StatusOK, 0)),
		byHostname(ipService(t, "1.2.3.4", http.StatusOK, 0)),
		byHostname(ipService(t, "1.2.3.4", http.StatusOK, 0)),
	)
	probe.lookupHost = func(context.Context, string, string) ([]net.IP, error) {
		return []net.IP{net.ParseIP("127.0.0.1")}, nil
	}
	if got := probe.checkHTTP(context.Background()); got != "1.2.3.4" {
		t.Fatalf("expected '1.2.3.4' with a working resolver, got %q", got)
	}

	probe.lookupHost = func(context.Context, string, string) ([]net.IP, error) { return nil, errors.New("no resolver") }
	if got := probe.checkHTTP(context.Background()); got != "1.2.3.4" {
		t.Errorf("expected '1.2.3.4' from remembered addresses with the resolver dead, got %q", got)
	}
}

// Remembered service addresses are handed out and taken back as plain data,
// so the daemon can keep them across restarts and reboots: a cold start on a
// network whose resolver is slow to come up must not wait on it either.
func TestIPProbe_HostCacheRoundTrip(t *testing.T) {
	addrs := func(ips ...string) []net.IP {
		out := make([]net.IP, 0, len(ips))
		for _, ip := range ips {
			out = append(out, net.ParseIP(ip))
		}
		return out
	}

	probe := NewIPv4Probe(nil)
	probe.lookupHost = func(context.Context, string, string) ([]net.IP, error) {
		return addrs("203.0.113.9", "203.0.113.1"), nil
	}
	probe.resolveHost(context.Background(), "ipservice.test")

	cache := probe.HostCache()
	if got := fmt.Sprint(cache["ipservice.test"]); got != "[203.0.113.1 203.0.113.9]" {
		t.Errorf("expected the addresses sorted so unchanged sets compare equal, got %s", got)
	}

	// The copy is independent of the probe
	cache["ipservice.test"][0] = net.ParseIP("192.0.2.1")
	if probe.HostCache()["ipservice.test"][0].String() != "203.0.113.1" {
		t.Error("expected HostCache to return a copy")
	}

	restored := NewIPv4Probe(nil)
	restored.RestoreHostCache(map[string][]net.IP{"ipservice.test": addrs("203.0.113.1")})
	restored.lookupHost = func(context.Context, string, string) ([]net.IP, error) { return nil, errors.New("no resolver") }
	ips, err := restored.resolveHost(context.Background(), "ipservice.test")
	if err != nil || len(ips) != 1 || ips[0].String() != "203.0.113.1" {
		t.Errorf("expected the restored address with the resolver dead, got %v, %v", ips, err)
	}

	t.Run("restoring nothing leaves the cache usable", func(t *testing.T) {
		probe := NewIPv4Probe(nil)
		probe.RestoreHostCache(nil)
		probe.lookupHost = func(context.Context, string, string) ([]net.IP, error) { return addrs("203.0.113.1"), nil }
		if _, err := probe.resolveHost(context.Background(), "ipservice.test"); err != nil {
			t.Errorf("unexpected error: %v", err)
		}
	})
}
