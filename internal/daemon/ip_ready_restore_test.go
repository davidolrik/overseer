package daemon

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.olrik.dev/overseer/internal/awareness/state"
	"go.olrik.dev/overseer/internal/core"
)

// A daemon that hot reloads restores its sensor state silently, and the
// readings that follow change nothing, so no transition ever writes the env
// files. The tunnel readiness gate reads the IPv4 recorded by that write and
// would hold every manual connect until it timed out. The restore itself
// must leave the env file and that record in step with the restored state.
func TestInitStateOrchestrator_RestoredPublicIPCountsAsWritten(t *testing.T) {
	quietLogger(t)
	tmpDir := t.TempDir()
	envPath := filepath.Join(tmpDir, "overseer.env")
	oldConfig := core.Config
	t.Cleanup(func() { core.Config = oldConfig })
	core.Config = &core.Configuration{
		ConfigPath: tmpDir,
		Companion:  core.CompanionSettings{HistorySize: 50},
		Locations:  map[string]*core.Location{},
		Contexts:   []*core.ContextRule{},
		Exports:    []core.ExportConfig{{Type: "dotenv", Path: envPath}},
	}

	online := true
	data, _ := json.MarshalIndent(SensorStateFile{
		Version:   sensorStateFileVersion,
		Timestamp: time.Now().Format(time.RFC3339),
		Sensors: []state.SensorCacheEntry{
			{Sensor: "tcp", Timestamp: time.Now().Format(time.RFC3339Nano), Online: &online},
			{Sensor: "public_ipv4", Timestamp: time.Now().Format(time.RFC3339Nano), IP: "203.0.113.7", Value: "203.0.113.7"},
		},
	}, "", "  ")
	if err := os.WriteFile(GetSensorStatePath(), data, 0600); err != nil {
		t.Fatal(err)
	}

	old := stateOrchestrator
	t.Cleanup(func() {
		stopStateOrchestrator()
		stateOrchestrator = old
	})
	d := &Daemon{tunnels: make(map[string]Tunnel)}
	d.ctx, d.cancelFunc = context.WithCancel(context.Background())
	t.Cleanup(d.cancelFunc)
	d.companionMgr = NewCompanionManager()
	if err := d.initStateOrchestrator(); err != nil {
		t.Fatalf("initStateOrchestrator failed: %v", err)
	}

	// Checked straight after init, before the live probes can report
	// anything and write the file themselves.
	if got := stateOrchestrator.LastWrittenPublicIPv4(); got != "203.0.113.7" {
		t.Errorf("expected the restored IPv4 to count as written, got %q", got)
	}
	content, err := os.ReadFile(envPath)
	if err != nil {
		t.Fatalf("expected the env file to be written on restore: %v", err)
	}
	if !strings.Contains(string(content), `OVERSEER_PUBLIC_IPV4="203.0.113.7"`) {
		t.Errorf("expected the env file to carry the restored IPv4, got:\n%s", content)
	}
}
