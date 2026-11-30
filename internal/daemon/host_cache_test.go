package daemon

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"go.olrik.dev/overseer/internal/awareness/state"
	"go.olrik.dev/overseer/internal/core"
)

// withHostCacheDaemon sets up a config dir and a running orchestrator and
// returns the daemon. Both are torn down with the test.
func withHostCacheDaemon(t *testing.T) *Daemon {
	t.Helper()
	quietLogger(t)

	tmpDir := t.TempDir()
	oldConfig := core.Config
	t.Cleanup(func() { core.Config = oldConfig })
	core.Config = &core.Configuration{
		ConfigPath: tmpDir,
		Companion:  core.CompanionSettings{HistorySize: 50},
		Locations:  map[string]*core.Location{},
		Contexts:   []*core.ContextRule{},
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
	return d
}

func TestLoadHostCache_FileDoesNotExist(t *testing.T) {
	oldConfig := core.Config
	t.Cleanup(func() { core.Config = oldConfig })
	core.Config = &core.Configuration{ConfigPath: t.TempDir()}

	loaded, err := LoadHostCache()
	if err != nil {
		t.Fatalf("expected no error for a missing file, got %v", err)
	}
	if loaded != nil {
		t.Error("expected nil for a missing file")
	}
}

func TestLoadHostCache_WrongVersion(t *testing.T) {
	oldConfig := core.Config
	t.Cleanup(func() { core.Config = oldConfig })
	core.Config = &core.Configuration{ConfigPath: t.TempDir()}

	data, _ := json.Marshal(HostCacheFile{Version: "0"})
	if err := os.WriteFile(GetHostCachePath(), data, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadHostCache(); err == nil {
		t.Error("expected an error for an unsupported version")
	}
}

func TestSaveHostCache_NilOrchestrator(t *testing.T) {
	old := stateOrchestrator
	t.Cleanup(func() { stateOrchestrator = old })
	stateOrchestrator = nil

	oldConfig := core.Config
	t.Cleanup(func() { core.Config = oldConfig })
	core.Config = &core.Configuration{ConfigPath: t.TempDir()}

	if err := SaveHostCache(); err != nil {
		t.Errorf("expected nil error for nil orchestrator, got %v", err)
	}
	if _, err := os.Stat(GetHostCachePath()); !os.IsNotExist(err) {
		t.Error("expected no file to be written")
	}
}

func TestSaveHostCache_EmptyCacheWritesNothing(t *testing.T) {
	withHostCacheDaemon(t)

	if err := SaveHostCache(); err != nil {
		t.Fatalf("SaveHostCache failed: %v", err)
	}
	if _, err := os.Stat(GetHostCachePath()); !os.IsNotExist(err) {
		t.Error("expected no file for an empty cache")
	}
}

func TestHostCache_RoundTrip(t *testing.T) {
	withHostCacheDaemon(t)

	stateOrchestrator.RestoreHostCache(state.HostCache{
		"ip4": {"ipservice.test": {net.ParseIP("203.0.113.1"), net.ParseIP("203.0.113.2")}},
		"ip6": {"ipservice.test": {net.ParseIP("2001:db8::1")}},
	})
	if err := SaveHostCache(); err != nil {
		t.Fatalf("SaveHostCache failed: %v", err)
	}

	loaded, err := LoadHostCache()
	if err != nil {
		t.Fatalf("LoadHostCache failed: %v", err)
	}
	if loaded == nil {
		t.Fatal("expected a cache file")
	}
	if got := loaded.Hosts["ip4"]["ipservice.test"]; len(got) != 2 || got[0].String() != "203.0.113.1" {
		t.Errorf("expected the ip4 addresses back, got %v", got)
	}
	if got := loaded.Hosts["ip6"]["ipservice.test"]; len(got) != 1 || got[0].String() != "2001:db8::1" {
		t.Errorf("expected the ip6 address back, got %v", got)
	}
	if _, err := os.Stat(GetHostCachePath() + ".tmp"); !os.IsNotExist(err) {
		t.Error("expected the temp file to be gone after an atomic write")
	}
}

// A daemon starting on a network whose resolver is not up yet must find the
// addresses from the previous run already in the probes.
func TestInitStateOrchestrator_RestoresHostCache(t *testing.T) {
	quietLogger(t)
	tmpDir := t.TempDir()
	oldConfig := core.Config
	t.Cleanup(func() { core.Config = oldConfig })
	core.Config = &core.Configuration{
		ConfigPath: tmpDir,
		Companion:  core.CompanionSettings{HistorySize: 50},
		Locations:  map[string]*core.Location{},
		Contexts:   []*core.ContextRule{},
	}

	data, _ := json.MarshalIndent(HostCacheFile{
		Version:   hostCacheFileVersion,
		Timestamp: time.Now().Format(time.RFC3339),
		Hosts:     state.HostCache{"ip4": {"ipservice.test": {net.ParseIP("203.0.113.1")}}},
	}, "", "  ")
	if err := os.WriteFile(filepath.Join(tmpDir, "host_cache.json"), data, 0600); err != nil {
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

	got := stateOrchestrator.GetHostCache()
	if ips := got["ip4"]["ipservice.test"]; len(ips) != 1 || ips[0].String() != "203.0.113.1" {
		t.Errorf("expected the saved address in the probe, got %v", got)
	}
	if _, err := os.Stat(filepath.Join(tmpDir, "host_cache.json")); err != nil {
		t.Error("expected the cache file to survive a restore; it is not a one-shot handover file")
	}
}

// The persist loop writes when the remembered addresses change and stays
// quiet otherwise, so a long-running daemon does not rewrite the file on
// every tick.
func TestPersistHostCache_WritesOnChangeOnly(t *testing.T) {
	oldConfig := core.Config
	t.Cleanup(func() { core.Config = oldConfig })
	core.Config = &core.Configuration{ConfigPath: t.TempDir()}

	d := &Daemon{}
	d.ctx, d.cancelFunc = context.WithCancel(context.Background())
	t.Cleanup(d.cancelFunc)

	var mu sync.Mutex
	var hosts state.HostCache
	setHosts := func(h state.HostCache) {
		mu.Lock()
		defer mu.Unlock()
		hosts = h
	}
	ticks := make(chan time.Time)
	done := make(chan struct{})
	go func() {
		d.persistHostCache(ticks, func() state.HostCache {
			mu.Lock()
			defer mu.Unlock()
			return hosts
		})
		close(done)
	}()
	tick := func() {
		ticks <- time.Now()
		// A second tick cannot be accepted before the first was handled.
		ticks <- time.Now()
	}

	tick()
	if _, err := os.Stat(GetHostCachePath()); !os.IsNotExist(err) {
		t.Fatal("expected nothing written while the cache is empty")
	}

	setHosts(state.HostCache{
		"ip4": {"ipservice.test": {net.ParseIP("203.0.113.1")}},
	})
	tick()
	first, err := os.Stat(GetHostCachePath())
	if err != nil {
		t.Fatalf("expected the cache to be written after it changed: %v", err)
	}

	time.Sleep(20 * time.Millisecond)
	tick()
	second, _ := os.Stat(GetHostCachePath())
	if !second.ModTime().Equal(first.ModTime()) {
		t.Error("expected no rewrite while the cache is unchanged")
	}

	setHosts(state.HostCache{
		"ip4": {"other.test": {net.ParseIP("203.0.113.9")}},
	})
	tick()
	loaded, err := LoadHostCache()
	if err != nil || loaded == nil || len(loaded.Hosts["ip4"]["other.test"]) != 1 {
		t.Errorf("expected the new entry on disk after a change, got %v, %v", loaded, err)
	}

	d.cancelFunc()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Error("expected the persist loop to stop with the daemon")
	}
}
