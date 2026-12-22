package daemon

import (
	"fmt"
	"log/slog"
	"time"

	"go.olrik.dev/overseer/internal/core"
	"go.olrik.dev/overseer/internal/db"
	"go.olrik.dev/overseer/internal/awareness"
	"go.olrik.dev/overseer/internal/awareness/state"
)

// stateOrchestrator is the state management system
var stateOrchestrator *state.Orchestrator

// initStateOrchestrator initializes the new state orchestrator
func (d *Daemon) initStateOrchestrator() error {
	// Convert location definitions from config
	locations := make(map[string]state.Location)
	for name, loc := range core.Config.Locations {
		stateLoc := state.Location{
			Name:        loc.Name,
			DisplayName: loc.DisplayName,
			Conditions:  loc.Conditions,
			Environment: loc.Environment,
		}
		// Convert structured condition if present
		if loc.Condition != nil {
			stateLoc.Condition = convertCondition(loc.Condition)
		}
		locations[name] = stateLoc
	}

	// Add default locations
	defaultOffline := state.Location{
		Name:        "offline",
		DisplayName: "Offline",
		Condition:   state.NewBooleanCondition("online", false),
		Environment: make(map[string]string),
	}
	defaultUnknown := state.Location{
		Name:        "unknown",
		DisplayName: "Unknown",
		Conditions:  map[string][]string{},
		Environment: make(map[string]string),
	}

	if userOffline, exists := locations["offline"]; exists {
		locations["offline"] = mergeStateLocation(defaultOffline, userOffline)
	} else {
		locations["offline"] = defaultOffline
	}

	if userUnknown, exists := locations["unknown"]; exists {
		locations["unknown"] = mergeStateLocation(defaultUnknown, userUnknown)
	} else {
		locations["unknown"] = defaultUnknown
	}

	// Convert rules
	rules := make([]state.Rule, 0, len(core.Config.Contexts)+1)
	var userUntrusted *state.Rule

	defaultUntrusted := state.Rule{
		Name:        "untrusted",
		DisplayName: "Untrusted",
		Conditions:  map[string][]string{},
		Environment: make(map[string]string),
		Actions: state.RuleActions{
			Connect:    []string{},
			Disconnect: []string{},
		},
	}

	for _, contextRule := range core.Config.Contexts {
		stateRule := state.Rule{
			Name:        contextRule.Name,
			DisplayName: contextRule.DisplayName,
			Locations:   contextRule.Locations,
			Conditions:  contextRule.Conditions,
			Environment: contextRule.Environment,
			Actions: state.RuleActions{
				Connect:    contextRule.Actions.Connect,
				Disconnect: contextRule.Actions.Disconnect,
			},
		}
		if contextRule.Condition != nil {
			stateRule.Condition = convertCondition(contextRule.Condition)
		}

		if stateRule.Name == "untrusted" {
			userUntrusted = &stateRule
			continue
		}
		rules = append(rules, stateRule)
	}

	// Add untrusted fallback at the end
	if userUntrusted != nil {
		rules = append(rules, mergeStateRule(defaultUntrusted, *userUntrusted))
	} else {
		rules = append(rules, defaultUntrusted)
	}

	// Create env writers
	var envWriters []state.EnvWriter
	for _, exportCfg := range core.Config.Exports {
		var writer state.EnvWriter
		var err error

		switch exportCfg.Type {
		case "dotenv":
			writer, err = state.NewDotenvWriter(exportCfg.Path)
		case "context":
			writer, err = state.NewContextWriter(exportCfg.Path)
		case "location":
			writer, err = state.NewLocationWriter(exportCfg.Path)
		case "public_ip":
			writer, err = state.NewPublicIPWriter(exportCfg.Path)
		default:
			slog.Warn("Unknown export type", "type", exportCfg.Type)
			continue
		}

		if err != nil {
			slog.Error("Failed to create export writer", "type", exportCfg.Type, "path", exportCfg.Path, "error", err)
			continue
		}
		envWriters = append(envWriters, writer)
	}

	// Collect tracked env vars from all rules, locations, and global environment
	trackedVars := collectTrackedEnvVars(rules, locations, core.Config.Environment)

	// Extract location hooks
	locationHooks := make(map[string]*state.HooksConfig)
	for name, loc := range core.Config.Locations {
		if loc.Hooks != nil {
			locationHooks[name] = convertHooksConfig(loc.Hooks)
		}
	}

	// Extract context hooks
	contextHooks := make(map[string]*state.HooksConfig)
	for _, ctx := range core.Config.Contexts {
		if ctx.Hooks != nil {
			contextHooks[ctx.Name] = convertHooksConfig(ctx.Hooks)
		}
	}

	// Extract global hooks
	var globalLocationHooks *state.HooksConfig
	if core.Config.GlobalLocationHooks != nil {
		globalLocationHooks = convertHooksConfig(core.Config.GlobalLocationHooks)
	}
	var globalContextHooks *state.HooksConfig
	if core.Config.GlobalContextHooks != nil {
		globalContextHooks = convertHooksConfig(core.Config.GlobalContextHooks)
	}

	// Create database logger adapter if database is available
	var dbLogger state.DatabaseLogger
	if d.database != nil {
		dbLogger = newDatabaseLoggerAdapter(d.database)
	}

	// Create orchestrator
	stateOrchestrator = state.NewOrchestrator(state.OrchestratorConfig{
		Rules:             rules,
		Locations:         locations,
		GlobalEnvironment: core.Config.Environment,
		EnvWriters:        envWriters,
		TrackedEnvVars:    trackedVars,
		PreferredIP:    core.Config.PreferredIP,
		PublicIPSource: core.Config.PublicIPSource,
		OnContextChange: func(from, to state.StateSnapshot, rule *state.Rule) {
			d.handleNewContextChange(from, to, rule)
		},
		OnOnlineChange:      d.handleOnlineChange,
		DatabaseLogger:      dbLogger,
		HistorySize:         200,
		Logger:              slog.Default(),
		LocationHooks:       locationHooks,
		ContextHooks:        contextHooks,
		GlobalLocationHooks: globalLocationHooks,
		GlobalContextHooks:  globalContextHooks,
	})

	// Set up hook event logger if database is available
	if d.database != nil {
		stateOrchestrator.SetHookEventLogger(func(identifier, eventType, details string) error {
			return d.database.LogTunnelEvent(identifier, eventType, details)
		})
	}

	// Restore sensor state from hot reload if available
	if sensorState, err := LoadSensorState(); err != nil {
		slog.Warn("Failed to load sensor state", "error", err)
	} else if sensorState != nil {
		slog.Info("Restoring sensor state from hot reload", "sensors", len(sensorState.Sensors))
		stateOrchestrator.RestoreSensorCache(sensorState.Sensors)
		// Remove the state file after successful restoration
		if err := RemoveSensorStateFile(); err != nil {
			slog.Warn("Failed to remove sensor state file", "error", err)
		}
	}

	// Seed the public IP probes with the service addresses remembered from
	// the previous run, so a resolver that is slow to come up after a reboot
	// or a network change does not delay the first TCP answer.
	if hostCache, err := LoadHostCache(); err != nil {
		slog.Warn("Failed to load host cache", "error", err)
	} else if hostCache != nil {
		slog.Debug("Restoring host cache", "families", len(hostCache.Hosts))
		stateOrchestrator.RestoreHostCache(hostCache.Hosts)
	}

	stateOrchestrator.Start()

	slog.Info("New state orchestrator started")
	return nil
}

// handleNewContextChange is the callback for the new state system
func (d *Daemon) handleNewContextChange(from, to state.StateSnapshot, rule *state.Rule) {
	slog.Info("Security context changed (new system)",
		"from_context", from.Context,
		"to_context", to.Context,
		"from_location", from.Location,
		"to_location", to.Location)

	// If location changed, reset retry counters for ALL tunnels
	if from.Location != to.Location {
		d.mu.Lock()
		resetCount := 0
		for alias, tunnel := range d.tunnels {
			if tunnel.RetryCount > 0 {
				tunnel.RetryCount = 0
				tunnel.NextRetryTime = time.Time{}
				d.tunnels[alias] = tunnel
				resetCount++
			}
		}
		d.mu.Unlock()

		if resetCount > 0 {
			slog.Info("Reset retry counters due to location change",
				"tunnels_reset", resetCount,
				"from_location", from.Location,
				"to_location", to.Location)
		}
	}

	// If no rule matched, nothing more to do
	if rule == nil {
		slog.Debug("No rule matched, skipping context change actions")
		return
	}

	slog.Debug("Context change with rule",
		"rule_name", rule.Name,
		"connect_count", len(rule.Actions.Connect),
		"disconnect_count", len(rule.Actions.Disconnect))

	// Check if we're online before attempting connections
	isOnline := to.Online

	if !isOnline && len(rule.Actions.Connect) > 0 {
		slog.Info("Skipping tunnel connections - currently offline",
			"context", to.Context,
			"tunnel_count", len(rule.Actions.Connect))
	}

	// Execute disconnect actions first (always, even when offline)
	for _, alias := range rule.Actions.Disconnect {
		d.mu.Lock()
		_, exists := d.tunnels[alias]
		d.mu.Unlock()

		if exists {
			slog.Info("Auto-disconnecting tunnel due to context change",
				"tunnel", alias,
				"context", to.Context)
			d.stopTunnel(alias, false)
		}
	}

	// Only execute connect actions if we're online
	if isOnline {
		for _, alias := range rule.Actions.Connect {
			d.mu.Lock()
			tunnel, exists := d.tunnels[alias]
			d.mu.Unlock()

			shouldConnect := false
			if !exists {
				shouldConnect = true
				slog.Info("Auto-connecting tunnel due to context change",
					"tunnel", alias,
					"context", to.Context)
			} else if tunnel.State == StateDisconnected || tunnel.State == StateReconnecting {
				shouldConnect = true
				slog.Info("Reconnecting tunnel due to context change",
					"tunnel", alias,
					"context", to.Context,
					"previous_state", tunnel.State,
					"previous_retry_count", tunnel.RetryCount)
				d.stopTunnel(alias, true) // forReconnect=true to preserve companions
			} else {
				slog.Debug("Skipping tunnel - already connected",
					"tunnel", alias,
					"state", tunnel.State,
					"pid", tunnel.Pid)
			}

			if shouldConnect {
				if d.isPublicIPStable() {
					resp := d.startTunnel(alias, nil) // Config environment is applied inside startTunnel
					failed := false
					for _, msg := range resp.Messages {
						if msg.Status == "ERROR" {
							failed = true
							slog.Error("Failed to start tunnel during context change",
								"tunnel", alias,
								"context", to.Context,
								"error", msg.Message)
						}
					}
					if failed && d.scheduleAutoConnectRetry(alias, 0, time.Now()) {
						// Retry in the background with the reconnect backoff
						go d.autoConnectTunnel(alias, to.Context, true)
					}
				} else {
					go d.startTunnelWhenIPReady(alias, to.Context)
				}
			}
		}
	}
}

// databaseLoggerAdapter adapts the database to the state.DatabaseLogger interface
type databaseLoggerAdapter struct {
	db *db.DB
}

func newDatabaseLoggerAdapter(database *db.DB) *databaseLoggerAdapter {
	return &databaseLoggerAdapter{db: database}
}

func (a *databaseLoggerAdapter) LogSensorChange(sensor, sensorType, oldValue, newValue string) error {
	return a.db.LogSensorChange(sensor, sensorType, oldValue, newValue)
}

func (a *databaseLoggerAdapter) LogContextChange(fromContext, toContext, fromLocation, toLocation, trigger string) error {
	// Log location first, then context (location determines context)
	if fromLocation != toLocation {
		if err := a.db.LogSensorChange("location", "string", fromLocation, toLocation); err != nil {
			return err
		}
	}
	if fromContext != toContext {
		if err := a.db.LogSensorChange("context", "string", fromContext, toContext); err != nil {
			return err
		}
	}
	return nil
}

// convertCondition converts from awareness.Condition interface to state.Condition
func convertCondition(cond interface{}) state.Condition {
	if cond == nil {
		return nil
	}

	switch c := cond.(type) {
	case *awareness.SensorCondition:
		if c.BoolValue != nil {
			return state.NewBooleanCondition(c.SensorName, *c.BoolValue)
		}
		return state.NewSensorCondition(c.SensorName, c.Pattern)

	case *awareness.GroupCondition:
		conditions := make([]state.Condition, len(c.Conditions))
		for i, child := range c.Conditions {
			conditions[i] = convertCondition(child)
		}
		if c.Operator == "any" {
			return state.NewAnyCondition(conditions...)
		}
		return state.NewAllCondition(conditions...)

	case awareness.Condition:
		// Try to convert via type assertion on methods
		// This handles cases where we have the interface but not the concrete type
		return nil

	default:
		return nil
	}
}

// mergeStateLocation merges user location with defaults
func mergeStateLocation(defaultLoc, userLoc state.Location) state.Location {
	merged := defaultLoc
	if userLoc.DisplayName != "" {
		merged.DisplayName = userLoc.DisplayName
	}
	if len(userLoc.Environment) > 0 {
		if merged.Environment == nil {
			merged.Environment = make(map[string]string)
		}
		for k, v := range userLoc.Environment {
			merged.Environment[k] = v
		}
	}
	return merged
}

// mergeStateRule merges user rule with defaults
func mergeStateRule(defaultRule, userRule state.Rule) state.Rule {
	merged := defaultRule
	if userRule.DisplayName != "" {
		merged.DisplayName = userRule.DisplayName
	}
	if len(userRule.Environment) > 0 {
		if merged.Environment == nil {
			merged.Environment = make(map[string]string)
		}
		for k, v := range userRule.Environment {
			merged.Environment[k] = v
		}
	}
	if len(userRule.Actions.Connect) > 0 || len(userRule.Actions.Disconnect) > 0 {
		merged.Actions = userRule.Actions
	}
	return merged
}

// collectTrackedEnvVars extracts all env var names from rules, locations, and global environment
func collectTrackedEnvVars(rules []state.Rule, locations map[string]state.Location, globalEnv map[string]string) []string {
	vars := make(map[string]bool)

	// Built-in OVERSEER_* variables that may be set in dotenv files
	builtinVars := []string{
		"OVERSEER_CONTEXT",
		"OVERSEER_CONTEXT_DISPLAY_NAME",
		"OVERSEER_LOCATION",
		"OVERSEER_LOCATION_DISPLAY_NAME",
		"OVERSEER_PUBLIC_IP",
		"OVERSEER_PUBLIC_IPV4",
		"OVERSEER_PUBLIC_IPV6",
		"OVERSEER_LOCAL_IP",
		"OVERSEER_LOCAL_IPV4",
	}
	for _, v := range builtinVars {
		vars[v] = true
	}

	for k := range globalEnv {
		vars[k] = true
	}

	for _, rule := range rules {
		for k := range rule.Environment {
			vars[k] = true
		}
	}

	for _, loc := range locations {
		for k := range loc.Environment {
			vars[k] = true
		}
	}

	result := make([]string, 0, len(vars))
	for v := range vars {
		result = append(result, v)
	}
	return result
}

// GetStateOrchestrator returns the current state orchestrator
func GetStateOrchestrator() *state.Orchestrator {
	return stateOrchestrator
}

// stopStateOrchestrator stops the state orchestrator
func stopStateOrchestrator() {
	if stateOrchestrator != nil {
		if err := SaveHostCache(); err != nil {
			slog.Warn("Failed to save host cache", "error", err)
		}
		stateOrchestrator.Stop()
		stateOrchestrator = nil
	}
}

// reloadStateOrchestrator reloads the state orchestrator with new config
func (d *Daemon) reloadStateOrchestrator() error {
	if stateOrchestrator == nil {
		return fmt.Errorf("state orchestrator not initialized")
	}

	// Convert new config to rules and locations
	locations := make(map[string]state.Location)
	for name, loc := range core.Config.Locations {
		stateLoc := state.Location{
			Name:        loc.Name,
			DisplayName: loc.DisplayName,
			Conditions:  loc.Conditions,
			Environment: loc.Environment,
		}
		if loc.Condition != nil {
			stateLoc.Condition = convertCondition(loc.Condition)
		}
		locations[name] = stateLoc
	}

	// Add defaults
	if _, exists := locations["offline"]; !exists {
		locations["offline"] = state.Location{
			Name:        "offline",
			DisplayName: "Offline",
			Condition:   state.NewBooleanCondition("online", false),
		}
	}
	if _, exists := locations["unknown"]; !exists {
		locations["unknown"] = state.Location{
			Name:        "unknown",
			DisplayName: "Unknown",
		}
	}

	rules := make([]state.Rule, 0, len(core.Config.Contexts)+1)
	for _, contextRule := range core.Config.Contexts {
		stateRule := state.Rule{
			Name:        contextRule.Name,
			DisplayName: contextRule.DisplayName,
			Locations:   contextRule.Locations,
			Conditions:  contextRule.Conditions,
			Environment: contextRule.Environment,
			Actions: state.RuleActions{
				Connect:    contextRule.Actions.Connect,
				Disconnect: contextRule.Actions.Disconnect,
			},
		}
		if contextRule.Condition != nil {
			stateRule.Condition = convertCondition(contextRule.Condition)
		}
		if stateRule.Name != "untrusted" {
			rules = append(rules, stateRule)
		}
	}

	// Add untrusted fallback
	rules = append(rules, state.Rule{
		Name:        "untrusted",
		DisplayName: "Untrusted",
	})

	stateOrchestrator.Reload(rules, locations, core.Config.Environment)
	return nil
}

// checkOnlineStatusNew checks online status using the new state system
func (d *Daemon) checkOnlineStatusNew() bool {
	if stateOrchestrator != nil {
		return stateOrchestrator.IsOnline()
	}
	return d.checkOnlineStatus()
}

// getContextStatusNew returns context status from new state system
func (d *Daemon) getContextStatusNew() (context, location string) {
	if stateOrchestrator != nil {
		state := stateOrchestrator.GetCurrentState()
		return state.Context, state.Location
	}
	return "", ""
}

// convertHooksConfig converts from core.HooksConfig to state.HooksConfig
func convertHooksConfig(hooks *core.HooksConfig) *state.HooksConfig {
	if hooks == nil {
		return nil
	}

	result := &state.HooksConfig{
		OnEnter: make([]state.HookConfig, len(hooks.OnEnter)),
		OnLeave: make([]state.HookConfig, len(hooks.OnLeave)),
	}

	for i, h := range hooks.OnEnter {
		result.OnEnter[i] = state.HookConfig{
			Command: h.Command,
			Timeout: h.Timeout,
		}
	}

	for i, h := range hooks.OnLeave {
		result.OnLeave[i] = state.HookConfig{
			Command: h.Command,
			Timeout: h.Timeout,
		}
	}

	return result
}
