package daemon

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"go.olrik.dev/overseer/internal/awareness/state"
	"go.olrik.dev/overseer/internal/core"
)

// HostCacheFile holds the public IP probes' remembered service addresses
// across daemon restarts and reboots. Unlike the sensor state file it is not
// a one-shot handover: it stays on disk and is rewritten as the addresses
// change, so a cold start on a network whose resolver is slow to come up can
// reach the HTTP services straight away.
type HostCacheFile struct {
	Version   string          `json:"version"`
	Timestamp string          `json:"timestamp"`
	Hosts     state.HostCache `json:"hosts"`
}

const hostCacheFileVersion = "1"

// hostCachePersistInterval is how often the daemon checks whether the
// remembered addresses have changed and need writing to disk.
const hostCachePersistInterval = time.Minute

// GetHostCachePath returns the path to the host cache file
func GetHostCachePath() string {
	return filepath.Join(core.Config.ConfigPath, "host_cache.json")
}

// SaveHostCache writes the remembered service addresses to disk. Nothing is
// written when there is no orchestrator or nothing has been remembered yet.
func SaveHostCache() error {
	if stateOrchestrator == nil {
		return nil
	}
	return writeHostCache(stateOrchestrator.GetHostCache())
}

func writeHostCache(hosts state.HostCache) error {
	if len(hosts) == 0 {
		return nil
	}

	data, err := json.MarshalIndent(HostCacheFile{
		Version:   hostCacheFileVersion,
		Timestamp: time.Now().Format(time.RFC3339),
		Hosts:     hosts,
	}, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal host cache: %w", err)
	}

	// Atomic write: write to temp file, then rename
	cachePath := GetHostCachePath()
	tempPath := cachePath + ".tmp"

	if err := os.WriteFile(tempPath, data, 0600); err != nil {
		return fmt.Errorf("failed to write host cache temp file: %w", err)
	}

	if err := os.Rename(tempPath, cachePath); err != nil {
		os.Remove(tempPath) // Clean up on error
		return fmt.Errorf("failed to rename host cache file: %w", err)
	}

	return nil
}

// LoadHostCache reads the host cache file from disk.
// Returns nil if the file doesn't exist (not an error - first run).
func LoadHostCache() (*HostCacheFile, error) {
	cachePath := GetHostCachePath()

	data, err := os.ReadFile(cachePath)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to read host cache file: %w", err)
	}

	var cacheFile HostCacheFile
	if err := json.Unmarshal(data, &cacheFile); err != nil {
		return nil, fmt.Errorf("failed to parse host cache file: %w", err)
	}

	if cacheFile.Version != hostCacheFileVersion {
		return nil, fmt.Errorf("unsupported host cache file version: %s (expected %s)", cacheFile.Version, hostCacheFileVersion)
	}

	return &cacheFile, nil
}

// startHostCachePersistence runs persistHostCache on a ticker until the
// daemon stops.
func (d *Daemon) startHostCachePersistence() {
	ticker := time.NewTicker(hostCachePersistInterval)
	go func() {
		defer ticker.Stop()
		d.persistHostCache(ticker.C, currentHostCache)
	}()
}

// currentHostCache is the remembered addresses of the running orchestrator,
// or nil when there is none.
func currentHostCache() state.HostCache {
	if stateOrchestrator == nil {
		return nil
	}
	return stateOrchestrator.GetHostCache()
}

// persistHostCache writes the remembered service addresses from snapshot to
// disk on each tick on which they differ from what was last written, and
// returns when the daemon's context ends. Address lists are kept sorted by
// the probes, so a resolver returning the same set in a different order is
// not a change.
func (d *Daemon) persistHostCache(ticks <-chan time.Time, snapshot func() state.HostCache) {
	var lastWritten []byte
	for {
		select {
		case <-d.ctx.Done():
			return
		case <-ticks:
		}

		hosts := snapshot()
		if len(hosts) == 0 {
			continue
		}
		encoded, err := json.Marshal(hosts)
		if err != nil {
			slog.Warn("Failed to encode host cache", "error", err)
			continue
		}
		if bytes.Equal(encoded, lastWritten) {
			continue
		}
		if err := writeHostCache(hosts); err != nil {
			slog.Warn("Failed to save host cache", "error", err)
			continue
		}
		lastWritten = encoded
		slog.Debug("Saved host cache", "path", GetHostCachePath())
	}
}
