package daemon

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/fsnotify/fsnotify"
	psnet "github.com/shirou/gopsutil/v3/net"
	"go.olrik.dev/overseer/internal/awareness"
	"go.olrik.dev/overseer/internal/awareness/state"
	"go.olrik.dev/overseer/internal/core"
	"go.olrik.dev/overseer/internal/db"
	"go.olrik.dev/overseer/internal/keyring"
	"go.olrik.dev/overseer/internal/service"
)

// Daemon manages the SSH tunnel processes and security context.
type Daemon struct {
	tunnels       map[string]Tunnel
	askpassTokens map[string]string // Maps token -> alias for validation
	connecting    map[string]bool   // Aliases with a connect in flight, to coalesce concurrent connect requests
	mu            sync.Mutex
	listener      net.Listener
	shutdownOnce  sync.Once
	logBroadcast  *LogBroadcaster   // For streaming logs to clients
	companionMgr  *CompanionManager // For managing companion scripts
	database      *db.DB            // Database for logging
	isRemote      bool              // Running on remote server (via SSH)
	handover      bool              // The next termination signal is a handover: leave tunnels running
	parentMonitor *ParentMonitor    // Monitors parent process in remote mode
	ctx           context.Context   // Context for lifecycle management
	cancelFunc    context.CancelFunc
	sshConfigFile string // Path to SSH config file (empty = use system default)

	// Test seams for the public-IP readiness gate. ipReady overrides
	// isPublicIPKnown when set; publicIPWaitTimeout overrides the default
	// wait when non-zero; publicIPLastSwitch overrides the orchestrator's
	// last-switch time when set.
	ipReady             func() bool
	publicIPWaitTimeout time.Duration
	publicIPLastSwitch  func() time.Time
}

type TunnelState string

const (
	StateConnecting   TunnelState = "connecting"
	StateConnected    TunnelState = "connected"
	StateDisconnected TunnelState = "disconnected"
	StateReconnecting TunnelState = "reconnecting"
)

type Tunnel struct {
	Hostname            string
	Pid                 int
	Cmd                 *exec.Cmd
	StartDate           time.Time // Original tunnel creation time
	LastConnectedTime   time.Time // Time of last successful connection (for age display)
	DisconnectedTime    time.Time // Time when connection was lost (for "disconnected since" display)
	AskpassToken        string    // Token for this tunnel's askpass validation
	RetryCount          int       // Current reconnection attempt number
	TotalReconnects     int       // Total successful reconnections (stability indicator)
	LastRetryTime       time.Time
	AutoReconnect       bool        // Whether to auto-reconnect on failure
	State               TunnelState // Current connection state
	NextRetryTime       time.Time   // When the next retry will occur
	Environment         map[string]string // Environment variables set on the SSH process (used with Match exec in ssh_config)
	HealthCheckFailures int         // Consecutive health check failures (requires multiple before killing)
	ResolvedHost        string      // Actual IP:port from SSH "Authenticated to" output
	JumpChain           []string    // All resolved IP:port hops in order (jump hosts first, destination last)
	HopAuths            []HopAuth   // How each hop authenticated, in connection order (jump hosts first, destination last)
	ControlPath         string      // This tunnel's ControlMaster socket path (from ssh -G), used to recognise hops of other tunnels that reuse it
}

// awaitingRetry reports whether this entry stands for an automatic connect
// that failed and is waiting to be tried again (see autoConnectTunnel). Such
// a tunnel has no ssh process: the entry exists so that the status shows the
// pending retry, and so that a disconnect or a retry reset reaches it.
func (t Tunnel) awaitingRetry() bool {
	return t.State == StateReconnecting && t.Cmd == nil && t.Pid == 0
}

// HopAuth records how one hop in a tunnel's connection chain authenticated,
// parsed from SSH's verbose output. With ProxyJump the child ssh processes
// inherit -v, so every hop reports its authentication, jump hosts first.
//
// A hop that goes through an existing ControlMaster socket (e.g. one owned by
// another tunnel to the same host) doesn't authenticate at all; it is marked
// Reused with the socket path. Identity/Method are then filled in from the
// tunnel owning that master when the status is reported.
type HopAuth struct {
	Identity    string `json:"identity,omitempty"`     // Key file or agent key comment (from "Server accepts key"), for publickey auth
	Method      string `json:"method,omitempty"`       // SSH authentication method (publickey, password, keyboard-interactive, ...)
	Reused      bool   `json:"reused,omitempty"`       // Hop went through an existing ControlMaster socket instead of authenticating
	ControlPath string `json:"control_path,omitempty"` // The master socket a reused hop went through
}

func New() *Daemon {
	ctx, cancel := context.WithCancel(context.Background())
	d := &Daemon{
		tunnels:       make(map[string]Tunnel),
		askpassTokens: make(map[string]string),
		connecting:    make(map[string]bool),
		logBroadcast:  NewLogBroadcaster(core.Config.Companion.HistorySize),
		companionMgr:  NewCompanionManager(),
		ctx:           ctx,
		cancelFunc:    cancel,
	}
	// Set token registrar so companions can register tokens for validation
	d.companionMgr.SetTokenRegistrar(func(token, alias string) {
		d.mu.Lock()
		d.askpassTokens[token] = alias
		d.mu.Unlock()
	})
	return d
}

// SetSSHConfigFile sets a custom SSH config file path. When set, all SSH
// invocations will use `-F <path>` instead of the system default config.
func (d *Daemon) SetSSHConfigFile(path string) {
	d.sshConfigFile = path
}

// mergeEnvironment merges user environment variables into default environment
// User variables take precedence over defaults
func mergeEnvironment(defaultEnv, userEnv map[string]string) map[string]string {
	merged := make(map[string]string)

	// Copy defaults
	for k, v := range defaultEnv {
		merged[k] = v
	}

	// Override/add user values
	for k, v := range userEnv {
		merged[k] = v
	}

	return merged
}

// mergeLocation merges a user-defined location with default location settings
// Preserves user customizations while applying defaults for missing fields
func mergeLocation(defaultLoc, userLoc awareness.Location) awareness.Location {
	merged := defaultLoc

	// User can override display name
	if userLoc.DisplayName != "" {
		merged.DisplayName = userLoc.DisplayName
	}

	// Merge environment variables (user vars override/extend defaults)
	if len(userLoc.Environment) > 0 {
		merged.Environment = mergeEnvironment(defaultLoc.Environment, userLoc.Environment)
	}

	// Note: We keep the default Conditions/Condition to ensure core matching logic stays correct
	// If user really wants to override, they can define a completely different location

	return merged
}

// mergeRule merges a user-defined context rule with default rule settings
// Preserves user customizations while applying defaults for missing fields
func mergeRule(defaultRule, userRule awareness.Rule) awareness.Rule {
	merged := defaultRule

	// User can override display name
	if userRule.DisplayName != "" {
		merged.DisplayName = userRule.DisplayName
	}

	// Merge environment variables (user vars override/extend defaults)
	if len(userRule.Environment) > 0 {
		merged.Environment = mergeEnvironment(defaultRule.Environment, userRule.Environment)
	}

	// User can override actions
	if len(userRule.Actions.Connect) > 0 || len(userRule.Actions.Disconnect) > 0 {
		merged.Actions = userRule.Actions
	}

	// Note: We keep the default Conditions/Condition to ensure core matching logic stays correct

	return merged
}

// calculateBackoff calculates the exponential backoff duration
func calculateBackoff(retryCount int) time.Duration {
	// Parse config values
	initialBackoffStr := core.Config.SSH.InitialBackoff
	maxBackoffStr := core.Config.SSH.MaxBackoff
	backoffFactor := core.Config.SSH.BackoffFactor

	initialBackoff, err := time.ParseDuration(initialBackoffStr)
	if err != nil {
		slog.Error(fmt.Sprintf("Invalid initial_backoff config: %v, using default 1s", err))
		initialBackoff = 1 * time.Second
	}

	maxBackoff, err := time.ParseDuration(maxBackoffStr)
	if err != nil {
		slog.Error(fmt.Sprintf("Invalid max_backoff config: %v, using default 5m", err))
		maxBackoff = 5 * time.Minute
	}

	if retryCount <= 0 {
		return initialBackoff
	}

	// Calculate exponential backoff: initialBackoff * (backoffFactor ^ retryCount)
	backoff := initialBackoff
	for i := 0; i < retryCount && backoff < maxBackoff; i++ {
		backoff *= time.Duration(backoffFactor)
	}

	// Cap at maxBackoff
	if backoff > maxBackoff {
		backoff = maxBackoff
	}

	return backoff
}

// Run starts the daemon's main loop.
func (d *Daemon) Run() {
	// Setup custom logger that broadcasts to connected clients
	d.setupLogging()

	// Check if running in remote mode (via SSH)
	d.isRemote = os.Getenv("SSH_CONNECTION") != ""
	if d.isRemote {
		slog.Info("Running in remote mode - will exit on SSH disconnect")

		// Start parent process monitoring for robust disconnect detection
		// This provides multi-layer protection:
		// - Layer 1: SIGHUP (handled below)
		// - Layer 2: Platform-specific parent death signal (Linux: prctl, only for direct parent)
		// - Layer 3: Process existence polling (all platforms, works for any PID)
		//
		// When started via 'overseer start', the monitor watches the shell PID (passed via
		// OVERSEER_MONITOR_PID env var). When started via 'overseer daemon', it watches
		// the SSH session (daemon's actual parent).
		d.parentMonitor = NewParentMonitor(d)
		d.parentMonitor.Start(d.ctx)
	}

	// Initialize database
	dbPath := filepath.Join(core.Config.ConfigPath, "overseer.db")
	database, err := db.Open(dbPath)
	if err != nil {
		slog.Error("Failed to open database", "error", err, "path", dbPath)
	} else {
		d.database = database
		// Don't use defer here - we'll close it explicitly in shutdown()
		// to avoid race condition where Run() returns and closes DB before shutdown() completes
		slog.Info("Database opened", "path", dbPath)

		// Log daemon start event
		version := core.FormatVersion(core.Version)
		if err := d.database.LogDaemonEvent("start", fmt.Sprintf("daemon started - version: %s, PID: %d, remote: %v", version, os.Getpid(), d.isRemote)); err != nil {
			slog.Error("Failed to log daemon start", "error", err)
		}

		// Set event logger for companion manager
		d.companionMgr.SetEventLogger(func(alias, eventType, details string) error {
			return d.database.LogTunnelEvent(alias, eventType, details)
		})
	}

	// Setup PID and socket files and ensure they are cleaned up on exit.
	socketPath := core.GetSocketPath()
	pidFilePath := core.GetPIDFilePath()

	// Try to create the socket listener
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		// Socket creation failed - this could be due to a stale socket file
		if _, statErr := os.Stat(socketPath); statErr == nil {
			// Socket file exists, try to connect to it to see if daemon is actually running
			conn, dialErr := net.Dial("unix", socketPath)
			if dialErr == nil {
				// Successfully connected, daemon is running
				conn.Close()
				slog.Error("Fatal: Daemon is already running")
				os.Exit(1)
			}
			// Connection failed, socket file is stale - remove it
			slog.Info(fmt.Sprintf("Removing stale socket file: %s", socketPath))
			if removeErr := os.Remove(socketPath); removeErr != nil {
				slog.Error(fmt.Sprintf("Fatal: Could not remove stale socket: %v", removeErr))
				os.Exit(1)
			}
			// Try to create listener again
			listener, err = net.Listen("unix", socketPath)
		}
		if err != nil {
			slog.Error(fmt.Sprintf("Fatal: Could not create socket listener: %v", err))
			os.Exit(1)
		}
	}

	os.WriteFile(pidFilePath, []byte(strconv.Itoa(os.Getpid())), 0o644)
	defer os.Remove(pidFilePath)
	defer os.Remove(socketPath)

	d.listener = listener
	slog.Info(fmt.Sprintf("Daemon listening on %s", socketPath))

	// Attempt to adopt existing tunnels from previous daemon (hot reload)
	// IMPORTANT: This must happen BEFORE initializing security manager
	// so that when the security manager evaluates context rules, it sees
	// the adopted tunnels and doesn't try to reconnect them
	adoptedTunnels := d.adoptExistingTunnels()
	adoptedCompanions := d.companionMgr.AdoptCompanions()
	if adoptedTunnels > 0 || adoptedCompanions > 0 {
		slog.Info("Hot reload complete",
			"adopted_tunnels", adoptedTunnels,
			"adopted_companions", adoptedCompanions)
	}

	// Adopt any ssh children still carrying our process_tag that didn't make
	// it into the state file (e.g. previous daemon killed without graceful
	// shutdown, or state file lost). Adopting preserves the live tunnels
	// rather than disrupting them.
	if adoptedOrphans := d.adoptOrphanedSSHProcesses(); len(adoptedOrphans) > 0 {
		slog.Info("Adopted orphan tunnels from previous daemon", "aliases", adoptedOrphans)
	}

	// Initialize state orchestrator (new centralized state management)
	if err := d.initStateOrchestrator(); err != nil {
		slog.Error("Failed to initialize state orchestrator", "error", err)
	} else {
		slog.Info("State orchestrator started")
		d.startHostCachePersistence()
	}

	// Start periodic health check loop for SSH tunnels
	d.startHealthCheckLoop()

	// Watch config file for changes
	d.watchConfig()

	// Handle signals
	shutdownChan := make(chan os.Signal, 1)
	hupChan := make(chan os.Signal, 1)
	signal.Notify(shutdownChan, syscall.SIGTERM, syscall.SIGINT)
	signal.Notify(hupChan, syscall.SIGHUP)

	// Graceful shutdown on SIGTERM/SIGINT
	go func() {
		<-shutdownChan
		if d.terminationPreservesTunnels() {
			slog.Info("Shutdown signal received during handover. Leaving tunnels running.")
			d.exitPreservingTunnels(0)
		}
		slog.Info("Shutdown signal received. Closing all tunnels.")
		d.shutdown()
		if d.listener != nil {
			d.listener.Close()
		}
		os.Exit(0)
	}()

	// Handle SIGHUP (SSH disconnect) in remote mode
	go func() {
		<-hupChan
		if d.isRemote {
			slog.Info("SIGHUP received in remote mode - SSH session disconnected. Shutting down.")
			if d.database != nil {
				d.database.LogDaemonEvent("ssh_disconnect", "SSH session ended, shutting down")
			}
			d.shutdown()
			if d.listener != nil {
				d.listener.Close()
			}
			os.Exit(0)
		} else {
			slog.Info("SIGHUP received (ignored - not in remote mode)")
		}
	}()

	// Accept connections in a loop
	for {
		conn, err := d.listener.Accept()
		if err != nil {
			if !strings.Contains(err.Error(), "use of closed network connection") {
				slog.Info(fmt.Sprintf("Error accepting connection: %v", err))
			}
			break
		}
		go d.handleConnection(conn)
	}
}

func (d *Daemon) handleConnection(conn net.Conn) {
	defer conn.Close()

	scanner := bufio.NewScanner(conn)
	if !scanner.Scan() {
		return
	}

	parts := strings.Fields(scanner.Text())
	if len(parts) == 0 {
		return
	}
	command, args := parts[0], parts[1:]

	// Log the command execution (skip VERSION as it's automatic, mask tokens in sensitive commands)
	if command != "VERSION" {
		logArgs := args
		// Mask tokens in commands that contain sensitive auth data
		switch command {
		case "ASKPASS":
			// ASKPASS <alias> <token> - mask token at index 1
			if len(args) >= 2 {
				logArgs = make([]string, len(args))
				copy(logArgs, args)
				logArgs[1] = "[MASKED]"
			}
		case "COMPANION_INIT":
			// COMPANION_INIT <tunnel> <name> <token> - mask token at index 2
			if len(args) >= 3 {
				logArgs = make([]string, len(args))
				copy(logArgs, args)
				logArgs[2] = "[MASKED]"
			}
		}

		if len(logArgs) > 0 {
			slog.Info(fmt.Sprintf("Executing command: %s %v", command, logArgs))
		} else {
			slog.Info(fmt.Sprintf("Executing command: %s", command))
		}
	}

	var response Response
	switch command {
	case "SSH_CONNECT":
		if len(args) > 0 {
			alias := args[0]
			cliEnv := make(map[string]string)
			force := false

			// Parse optional flags: --env=KEY=VALUE, --force
			for _, arg := range args[1:] {
				switch {
				case strings.HasPrefix(arg, "--env="):
					kv := strings.TrimPrefix(arg, "--env=")
					if idx := strings.Index(kv, "="); idx > 0 {
						cliEnv[kv[:idx]] = kv[idx+1:]
					}
				case arg == "--force":
					force = true
				}
			}

			// Use streaming to send progress messages as they occur
			stream := NewStreamingResponse(conn)
			response = d.startTunnelStreaming(alias, cliEnv, stream, force)
		}
	case "SSH_DISCONNECT":
		if len(args) > 0 {
			response = d.stopTunnel(args[0], false)
		}
	case "SSH_DISCONNECT_ALL":
		for alias := range d.tunnels {
			stopResponse := d.stopTunnel(alias, false)
			response.AddMessage(stopResponse.Messages[0].Message, stopResponse.Messages[0].Status)
		}
	case "SSH_RECONNECT":
		if len(args) > 0 {
			alias := args[0]
			force := false
			for _, arg := range args[1:] {
				if arg == "--force" {
					force = true
				}
			}

			// Get existing environment before stopping (to preserve on reconnect)
			d.mu.Lock()
			var env map[string]string
			tunnel, tunnelExists := d.tunnels[alias]
			if tunnelExists {
				env = tunnel.Environment
			}
			d.mu.Unlock()

			stream := NewStreamingResponse(conn)

			if !tunnelExists {
				// Tunnel not connected — warn and fall through to connect
				slog.Warn(fmt.Sprintf("Reconnect requested for '%s' but tunnel is not connected", alias))
				stream.WriteMessage(fmt.Sprintf("Tunnel '%s' is not connected. Connecting...", alias), "WARN")
			} else {
				// Stop tunnel but preserve companions
				stopResponse := d.stopTunnel(alias, true)
				if len(stopResponse.Messages) > 0 && stopResponse.Messages[0].Status == "ERROR" {
					response = stopResponse
					break
				}
			}

			response = d.startTunnelStreaming(alias, env, stream, force)
		}
	case "RELOAD":
		// Hot reload: save tunnel, companion, and sensor state before stopping
		slog.Info("Reload command received. Saving state for hot reload...")
		if err := d.saveStateForHandover(); err != nil {
			response.AddMessage(fmt.Sprintf("Failed to save tunnel state: %v", err), "ERROR")
			conn.Write([]byte(response.ToJSON()))
			return
		}
		response.AddMessage("State saved, shutting down for reload", "INFO")
		// Send response before shutting down
		conn.Write([]byte(response.ToJSON()))
		// Under a service manager the exit status is what asks it for the new daemon.
		d.exitPreservingTunnels(reloadExitCode(service.Managed()))
	case "HANDOVER":
		// The client is about to re-register the service, which makes the
		// service manager terminate this daemon. Save state now and treat
		// that termination like a reload, so the tunnels survive into the
		// daemon the new registration starts.
		slog.Info("Handover command received. Saving state; the next termination preserves tunnels")
		if err := d.saveStateForHandover(); err != nil {
			response.AddMessage(fmt.Sprintf("Failed to save tunnel state: %v", err), "ERROR")
			break
		}
		d.armHandover()
		response.AddMessage("State saved; the next termination leaves tunnels running", "INFO")
	case "STOP":
		response = d.stopDaemon()
		// Send response before shutting down
		conn.Write([]byte(response.ToJSON()))
		// Shutdown the daemon
		slog.Info("Stop command received. Shutting down daemon.")
		d.shutdown()
		// Close listener to unblock Accept() loop and allow clean exit
		if d.listener != nil {
			d.listener.Close()
		}
		os.Exit(0) // Exit after shutdown completes
	case "STATUS":
		response = d.getStatus()
	case "VERSION":
		response = d.getVersion()
	case "ASKPASS":
		if len(args) >= 2 {
			response = d.handleAskpass(args[0], args[1])
		} else {
			response.AddMessage("Invalid ASKPASS command", "ERROR")
		}
	case "RESET":
		response = d.resetRetries()
	case "LOGS":
		// Handle log streaming - don't send JSON response, just stream logs
		// Parse optional lines count, no_history flag, and log level.
		// Level is passed as a string (e.g. "debug", "info") and controls
		// which entries count toward the -L history limit.
		historyLines := 20 // default
		showHistory := true
		minLevel := state.LogInfo
		for _, arg := range args {
			switch arg {
			case "no_history":
				showHistory = false
			case "debug":
				minLevel = state.LogDebug
			default:
				if n, err := strconv.Atoi(arg); err == nil {
					historyLines = n
				}
			}
		}
		d.handleLogsWithHistory(conn, showHistory, historyLines, minLevel)
		return // Don't send JSON response
	case "ATTACH":
		// Stream raw slog output for debugging
		// Parse optional lines count and no_history flag
		historyLines := 20 // default
		showHistory := true
		if len(args) >= 1 {
			if n, err := strconv.Atoi(args[0]); err == nil {
				historyLines = n
			}
			// Check for no_history flag (in 1st or 2nd position)
			if args[0] == "no_history" || (len(args) >= 2 && args[1] == "no_history") {
				showHistory = false
			}
		}
		d.handleAttachWithHistory(conn, showHistory, historyLines)
		return // Don't send JSON response
	case "CONTEXT_STATUS":
		// Parse optional event limit parameter (default: 20)
		limit := 20
		if len(args) > 0 {
			if parsedLimit, err := strconv.Atoi(args[0]); err == nil && parsedLimit > 0 {
				limit = parsedLimit
			}
		}
		response = d.getContextStatus(limit)
	case "COMPANION_STATUS":
		status := d.companionMgr.GetCompanionStatus()
		response.Data = map[string]interface{}{"companions": status}
		response.AddMessage("Companion status retrieved", "INFO")
	case "COMPANION_INIT":
		// Internal command for companion wrapper to validate token and get command
		// Like ASKPASS, validates token and returns useful data
		if len(args) >= 3 {
			response = d.handleCompanionInit(args[0], args[1], args[2])
		} else {
			response.AddMessage("Usage: COMPANION_INIT <tunnel> <name> <token>", "ERROR")
		}
	case "COMPANION_ATTACH":
		if len(args) >= 2 {
			// Parse optional lines count and no_history flag
			historyLines := 20 // default
			showHistory := true
			if len(args) >= 3 {
				if n, err := strconv.Atoi(args[2]); err == nil {
					historyLines = n
				}
				// Check for no_history flag (in 3rd or 4th position)
				if args[2] == "no_history" || (len(args) >= 4 && args[3] == "no_history") {
					showHistory = false
				}
			}
			d.companionMgr.HandleCompanionAttach(conn, args[0], args[1], showHistory, historyLines)
			return // Don't send JSON response
		}
		response.AddMessage("Usage: COMPANION_ATTACH <tunnel> <name> [lines]", "ERROR")
	case "COMPANION_START":
		if len(args) >= 2 {
			// Check if tunnel is running
			d.mu.Lock()
			_, tunnelExists := d.tunnels[args[0]]
			d.mu.Unlock()
			if !tunnelExists {
				response.AddMessage(fmt.Sprintf("Tunnel '%s' is not running", args[0]), "ERROR")
			} else if err := d.companionMgr.StartSingleCompanion(args[0], args[1]); err != nil {
				response.AddMessage(fmt.Sprintf("Failed to start companion: %v", err), "ERROR")
			} else {
				response.AddMessage(fmt.Sprintf("Companion '%s' started for tunnel '%s'", args[1], args[0]), "INFO")
			}
		} else {
			response.AddMessage("Usage: COMPANION_START <tunnel> <name>", "ERROR")
		}
	case "COMPANION_STOP":
		if len(args) >= 2 {
			if err := d.companionMgr.StopSingleCompanion(args[0], args[1]); err != nil {
				response.AddMessage(fmt.Sprintf("Failed to stop companion: %v", err), "ERROR")
			} else {
				response.AddMessage(fmt.Sprintf("Companion '%s' stopped for tunnel '%s'", args[1], args[0]), "INFO")
			}
		} else {
			response.AddMessage("Usage: COMPANION_STOP <tunnel> <name>", "ERROR")
		}
	case "COMPANION_RESTART":
		if len(args) >= 2 {
			// Check if tunnel is running
			d.mu.Lock()
			_, tunnelExists := d.tunnels[args[0]]
			d.mu.Unlock()
			if !tunnelExists {
				response.AddMessage(fmt.Sprintf("Tunnel '%s' is not running", args[0]), "ERROR")
			} else if err := d.companionMgr.RestartSingleCompanion(args[0], args[1]); err != nil {
				response.AddMessage(fmt.Sprintf("Failed to restart companion: %v", err), "ERROR")
			} else {
				response.AddMessage(fmt.Sprintf("Companion '%s' restarted for tunnel '%s'", args[1], args[0]), "INFO")
			}
		} else {
			response.AddMessage("Usage: COMPANION_RESTART <tunnel> <name>", "ERROR")
		}
	default:
		response.AddMessage("Unknown command.", "ERROR")
	}
	conn.Write([]byte(response.ToJSON()))
}

// startTunnelStreaming starts a tunnel with optional streaming of progress messages.
// If stream is non-nil, progress messages are written as they occur.
// force controls how a conflicting foreign mux master (left behind by a
// non-overseer ssh/scp/rsync with ControlPersist) is handled: force=true
// evicts it and proceeds; force=false reports it with a process tree and
// fails, preserving any active user session.
// companionProgressStatus maps a companion progress message to the status it
// is reported with: the script's own output is debug detail, a failure is a
// warning, and the daemon's account of events is plain information.
func companionProgressStatus(p CompanionProgress) string {
	switch {
	case p.IsError:
		return "WARN"
	case p.IsOutput:
		return "DEBUG"
	default:
		return "INFO"
	}
}

func (d *Daemon) startTunnelStreaming(alias string, cliEnv map[string]string, stream *StreamingResponse, force bool) Response {
	response := Response{}

	// Helper to send a message - streams if available, otherwise adds to response
	sendMessage := func(message, status string) {
		if stream != nil {
			stream.WriteMessage(message, status)
		} else {
			response.AddMessage(message, status)
		}
	}

	// A manual connect (streaming) can arrive the instant the daemon
	// autostarts — before sensors have populated OVERSEER_PUBLIC_IP, which
	// SSH Match rules depend on. Wait for it first so the tunnel connects
	// with the right network context. The automatic context-change path
	// (stream == nil) does its own gating and must not double-wait here.
	if stream != nil {
		d.waitForPublicIP(func() {
			sendMessage("Waiting for network context (public IP)...", "INFO")
		})
	}

	// Pull in any stranded overseer ssh children before we evaluate the
	// alias. If the master that's about to cause a "mux conflict" turns out
	// to be one of our own, this turns the conflict into an adoption.
	// Runs unlocked because adoptTunnel takes d.mu itself.
	for _, adopted := range d.adoptOrphanedSSHProcesses() {
		sendMessage(
			fmt.Sprintf("Adopted existing tunnel '%s' from a previous daemon", adopted),
			"INFO",
		)
	}

	// Note: We cannot use defer d.mu.Unlock() here because we need to unlock
	// early (before waiting for connection verification) and the function continues
	// to execute afterward. Using defer would cause a double-unlock panic.
	d.mu.Lock()

	// Coalesce with any connect already in flight for this alias — e.g. an
	// auto-connect rule racing a manual `connect`, or a duplicate request.
	// Report success and let the in-flight connect finish rather than
	// spawning a second ssh (which races into a hard port conflict).
	if d.connecting[alias] {
		d.mu.Unlock()
		sendMessage(fmt.Sprintf("Tunnel '%s' connection already in progress.", alias), "INFO")
		return response
	}

	// A tunnel that is waiting to retry a failed automatic connect has no
	// process, so there is nothing in flight to coalesce with: this connect
	// is its next attempt.
	if existingTunnel, exists := d.tunnels[alias]; exists && existingTunnel.awaitingRetry() {
		delete(d.tunnels, alias)
	}

	if existingTunnel, exists := d.tunnels[alias]; exists {
		switch {
		case existingTunnel.State == StateConnecting || existingTunnel.State == StateReconnecting:
			// A connect is mid-flight (e.g. the monitor's auto-reconnect).
			// Its TCP isn't up yet, so a health check would read it as stale
			// and respawn — coalesce instead of double-connecting.
			d.mu.Unlock()
			sendMessage(fmt.Sprintf("Tunnel '%s' connection already in progress.", alias), "INFO")
			return response
		case d.checkTunnelHealth(alias, existingTunnel.Pid):
			// Already connected — an explicit connect is idempotent.
			d.mu.Unlock()
			sendMessage(fmt.Sprintf("Tunnel '%s' is already connected.", alias), "INFO")
			return response
		}

		// Process is dead - clean up the stale entry and proceed with connection
		slog.Info("Cleaning up stale tunnel entry", "alias", alias, "old_pid", existingTunnel.Pid)
		if existingTunnel.AskpassToken != "" {
			delete(d.askpassTokens, existingTunnel.AskpassToken)
		}
		delete(d.tunnels, alias)

		// Log to database
		if d.database != nil {
			if err := d.database.LogTunnelEvent(alias, "stale_cleanup", fmt.Sprintf("Cleaned up stale tunnel entry (PID %d was dead)", existingTunnel.Pid)); err != nil {
				slog.Error("Failed to log stale cleanup", "error", err)
			}
		}
	}

	// Reserve this connect so concurrent requests coalesce above. Cleared
	// when this function returns (success or failure); by then the tunnel is
	// either StateConnected or removed, so a later connect sees the real
	// state. All return paths below leave d.mu unlocked, so this defer can
	// take the lock safely.
	d.connecting[alias] = true
	defer func() {
		d.mu.Lock()
		delete(d.connecting, alias)
		d.mu.Unlock()
	}()

	// Mux conflict pre-check: a non-overseer ssh with ControlPersist may have
	// left a live mux master bound to this alias. If we connected with
	// ControlMaster=auto in that state we'd join it as a slave: the forwards
	// would belong to someone else's connection and die with it, so we handle
	// the conflict up-front instead. A forced connect evicts the master, but
	// does so right before spawning ssh (below) to keep the window in which
	// another client can take the alias as short as possible.
	if !force {
		if pid, alive, err := checkMuxMaster(alias, d.sshConfigFile); err == nil && alive {
			d.mu.Unlock()
			reportMuxConflict(alias, pid, sendMessage)
			return response
		}
	}

	// Start or restart companion scripts before establishing SSH tunnel
	// Unlock mutex during companion startup since it may take time
	if tunnelConfig := core.Config.Tunnels[alias]; tunnelConfig != nil && len(tunnelConfig.Companions) > 0 {
		d.mu.Unlock()

		// Every progress message, including the companion's own output while
		// it is being waited on, goes to the client so a stuck script can be
		// seen for what it is rather than as a silent minute.
		onProgress := func(p CompanionProgress) {
			sendMessage(p.Message, companionProgressStatus(p))
		}

		// Check if companions already exist (reconnect case)
		if d.companionMgr.HasRunningCompanions(alias) {
			// Reconnect case - restart existing companions in place to preserve attach connections
			sendMessage("Restarting companion scripts...", "INFO")
			if err := d.companionMgr.RestartCompanions(alias, onProgress); err != nil {
				sendMessage(fmt.Sprintf("Failed to restart companions: %v", err), "WARN")
			}
		} else {
			// Fresh start - start new companions
			err := d.companionMgr.StartCompanions(alias, tunnelConfig.Companions, onProgress)
			if err != nil {
				sendMessage(fmt.Sprintf("Companion script failed: %v", err), "ERROR")
				return response
			}
		}
		d.mu.Lock()
	}

	// Execute before_connect hooks (after companions ready, before SSH connection)
	// Order: global hooks first, then specific hooks (setup order)
	if core.Config.GlobalTunnelHooks != nil && len(core.Config.GlobalTunnelHooks.BeforeConnect) > 0 {
		d.executeTunnelHooks(alias, "before_connect", core.Config.GlobalTunnelHooks.BeforeConnect, StateConnecting)
	}
	if tunnelConfig := core.Config.Tunnels[alias]; tunnelConfig != nil && tunnelConfig.Hooks != nil && len(tunnelConfig.Hooks.BeforeConnect) > 0 {
		d.executeTunnelHooks(alias, "before_connect", tunnelConfig.Hooks.BeforeConnect, StateConnecting)
	}

	// Check if a password is stored for this alias
	hasPassword := keyring.HasPassword(alias)

	// Merge environment variables: state-computed → tunnel config → CLI -E
	mergedEnv := make(map[string]string)
	if orch := GetStateOrchestrator(); orch != nil {
		for k, v := range orch.BuildSSHEnv() {
			mergedEnv[k] = v
		}
	} else {
		for k, v := range core.Config.Environment {
			mergedEnv[k] = v
		}
	}
	if tunnelConfig := core.Config.Tunnels[alias]; tunnelConfig != nil {
		for k, v := range tunnelConfig.Environment {
			mergedEnv[k] = v
		}
	}
	for k, v := range cliEnv {
		mergedEnv[k] = v
	}

	// Resolve ProxyJump chain from SSH config for multi-hop display
	jumpChain := resolveJumpChain(alias, mergedEnv, d.sshConfigFile)
	controlPath := resolveControlPath(alias, mergedEnv, d.sshConfigFile)

	sshArgs := buildTunnelSSHArgs(alias, d.sshConfigFile, core.Config.SSH.ServerAliveInterval, core.Config.SSH.ServerAliveCountMax)

	// Wait for connection verification (indefinitely until success or failure).
	// A streaming client gets ssh's own progress meanwhile; the automatic
	// path has nobody watching, and the daemon log carries those lines anyway.
	var onSSHLine func(string)
	if stream != nil {
		onSSHLine = func(line string) {
			sendMessage("[ssh] "+line, "DEBUG")
		}
	}

	// A forced connect evicts whatever ControlMaster holds this alias and then
	// races every client that was waiting on that master to become the new
	// one. ssh only claims the control socket and binds its forwards after it
	// has authenticated, so that window cannot be closed, only kept short and
	// retried across: evict immediately before spawning, and when our ssh
	// fails while a fresh master has taken the alias, evict that one too and
	// spawn again, up to muxEvictAttempts times. d.mu is held at the top of
	// every pass and released before verification.
	var cmd *exec.Cmd
	for attempt := 1; ; attempt++ {
		if force {
			if pid, alive, err := checkMuxMaster(alias, d.sshConfigFile); err == nil && alive {
				sendMessage(fmt.Sprintf("Evicting existing SSH ControlMaster for '%s' (pid %d)...", alias, pid), "INFO")
				evictMuxMaster(alias, d.sshConfigFile)
			}
		}

		cmd = exec.Command("ssh", sshArgs...)
		cmd.Env = os.Environ()

		// Apply merged environment variables to SSH process
		for k, v := range mergedEnv {
			cmd.Env = append(cmd.Env, k+"="+v)
		}

		// Make tunnel process independent - survives daemon death (for hot reload)
		cmd.SysProcAttr = &syscall.SysProcAttr{
			Setsid: true, // Create new session, detach from parent
		}

		// Capture stderr to monitor connection status
		stderrPipe, err := cmd.StderrPipe()
		if err != nil {
			d.mu.Unlock()
			sendMessage(fmt.Sprintf("Failed to create stderr pipe: %v", err), "ERROR")
			return response
		}

		var token string
		if hasPassword {
			// Configure SSH to use overseer binary as askpass helper
			token, err = keyring.ConfigureSSHAskpass(cmd, alias)
			if err != nil {
				d.mu.Unlock()
				sendMessage(fmt.Sprintf("Failed to configure askpass: %v", err), "ERROR")
				return response
			}

			// Store token for validation when askpass command calls back
			d.askpassTokens[token] = alias
		}

		err = cmd.Start()
		if err != nil {
			if token != "" {
				delete(d.askpassTokens, token)
			}
			d.mu.Unlock()
			sendMessage(fmt.Sprintf("Failed to launch SSH process for '%s': %v", alias, err), "ERROR")
			return response
		}

		now := time.Now()
		d.tunnels[alias] = Tunnel{
			Hostname:          alias,
			Pid:               cmd.Process.Pid,
			Cmd:               cmd,
			StartDate:         now,
			LastConnectedTime: now,
			AskpassToken:      token,
			RetryCount:        0,
			AutoReconnect:     core.Config.SSH.ReconnectEnabled, // Use config value
			State:             StateConnecting,                  // Initial state is connecting, updated to connected after verification
			Environment:       mergedEnv,                         // Store environment for reconnection
			JumpChain:         jumpChain,
			ControlPath:       controlPath,
		}
		slog.Info(fmt.Sprintf("Attempting to start tunnel for '%s' (PID %d)", alias, cmd.Process.Pid))

		// Unlock mutex before waiting for connection verification.
		// We cannot use defer because the function continues executing after this unlock.
		d.mu.Unlock()

		connectionResult := make(chan error, 1)
		go d.verifyConnection(stderrPipe, alias, connectionResult, onSSHLine)

		// Wait for either success or failure - no timeout
		err = <-connectionResult
		if err == nil {
			break
		}

		// Lost the race for the ControlMaster: a master that is not our
		// process now holds this alias. Clean up our ssh and go round again.
		if force && attempt < muxEvictAttempts {
			if pid, alive, checkErr := checkMuxMaster(alias, d.sshConfigFile); checkErr == nil && alive && pid != cmd.Process.Pid {
				message := fmt.Sprintf("Tunnel '%s' lost its ControlMaster to pid %d while connecting (%v); evicting it and retrying (attempt %d/%d)...",
					alias, pid, err, attempt+1, muxEvictAttempts)
				slog.Warn(message)
				sendMessage(message, "WARN")

				d.mu.Lock()
				if tunnel, exists := d.tunnels[alias]; exists {
					tunnel.Cmd.Process.Kill()
					if tunnel.AskpassToken != "" {
						delete(d.askpassTokens, tunnel.AskpassToken)
					}
					delete(d.tunnels, alias)
				}
				continue
			}
		}

		d.reportConnectFailure(alias, mergedEnv, err, sendMessage)

		// Log to database
		if d.database != nil {
			details := fmt.Sprintf("Failed: %v", err)
			if dbErr := d.database.LogTunnelEvent(alias, "connect_failed", details); dbErr != nil {
				slog.Error("Failed to log tunnel connect failure", "error", dbErr)
			}
		}

		// Clean up the failed tunnel
		d.mu.Lock()
		if tunnel, exists := d.tunnels[alias]; exists {
			tunnel.Cmd.Process.Kill()
			if tunnel.AskpassToken != "" {
				delete(d.askpassTokens, tunnel.AskpassToken)
			}
			delete(d.tunnels, alias)
		}
		d.mu.Unlock()

		// Stop companions (unless persistent)
		d.companionMgr.StopCompanions(alias)

		return response
	}

	// Log success in daemon
	slog.Info(fmt.Sprintf("Tunnel '%s' connected successfully (PID %d)", alias, cmd.Process.Pid))

	// Update state to connected now that verification passed
	d.mu.Lock()
	if t, exists := d.tunnels[alias]; exists {
		t.State = StateConnected
		t.LastConnectedTime = time.Now()
		d.tunnels[alias] = t
	}
	d.mu.Unlock()

	// Log to database
	if d.database != nil {
		details := fmt.Sprintf("PID: %d", cmd.Process.Pid)
		if err := d.database.LogTunnelEvent(alias, "connect", details); err != nil {
			slog.Error("Failed to log tunnel connect event", "error", err)
		}
	}

	// Trigger context check after successful SSH connection
	// Trigger state check after SSH connect
	if stateOrchestrator != nil {
		stateOrchestrator.TriggerCheck("ssh_connect")
	}

	// Execute after_connect hooks (after successful connection)
	// Order: specific hooks first, then global hooks (LIFO/cleanup order)
	if tunnelConfig := core.Config.Tunnels[alias]; tunnelConfig != nil && tunnelConfig.Hooks != nil && len(tunnelConfig.Hooks.AfterConnect) > 0 {
		d.executeTunnelHooks(alias, "after_connect", tunnelConfig.Hooks.AfterConnect, StateConnected)
	}
	if core.Config.GlobalTunnelHooks != nil && len(core.Config.GlobalTunnelHooks.AfterConnect) > 0 {
		d.executeTunnelHooks(alias, "after_connect", core.Config.GlobalTunnelHooks.AfterConnect, StateConnected)
	}

	// Send success message to client
	sendMessage(fmt.Sprintf("Tunnel '%s' connected successfully.", alias), "INFO")

	// This goroutine monitors the tunnel process and handles reconnection
	go d.monitorTunnel(alias)

	return response
}

// startTunnel starts a tunnel without streaming (used for reconnection).
// Always evicts a conflicting mux master (force=true) because the callers are
// all non-interactive: daemon-driven auto-reconnects, context/IP changes, and
// adopted-tunnel recovery.
func (d *Daemon) startTunnel(alias string, env map[string]string) Response {
	return d.startTunnelStreaming(alias, env, nil, true)
}

// defaultPublicIPWaitTimeout bounds how long a manual connect waits for the
// public IP to be discovered before proceeding with whatever network state is
// known. The address must be seen in two consecutive probe readings, and a
// probe cycle can take up to ~10s when a service is slow to answer, so this
// allows for two full cycles.
const defaultPublicIPWaitTimeout = 20 * time.Second

// isPublicIPReady reports whether the public IP is known, honouring the
// ipReady test seam when set.
func (d *Daemon) isPublicIPReady() bool {
	if d.ipReady != nil {
		return d.ipReady()
	}
	return d.isPublicIPKnown()
}

// waitForPublicIP blocks until the public IP is known or the wait times out,
// so a manually requested tunnel isn't started before OVERSEER_PUBLIC_IP is
// populated (SSH Match rules depend on it). notify is invoked once, only when
// we actually have to wait, so the caller can surface progress.
func (d *Daemon) waitForPublicIP(notify func()) {
	timeout := d.publicIPWaitTimeout
	if timeout == 0 {
		timeout = defaultPublicIPWaitTimeout
	}
	d.waitForPublicIPWith(d.isPublicIPReady, timeout, 200*time.Millisecond, notify)
}

// waitForPublicIPWith is waitForPublicIP with the readiness check, timeout and
// poll interval injected, for testing.
func (d *Daemon) waitForPublicIPWith(ready func() bool, timeout, interval time.Duration, notify func()) {
	if ready() {
		return
	}
	if notify != nil {
		notify()
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		time.Sleep(interval)
		if ready() {
			return
		}
	}
	slog.Warn("Timed out waiting for public IP, proceeding with current network state")
}

// isPublicIPKnown returns true if the public IPv4 has been determined, has
// settled (seen in consecutive probe readings, so a flapping uplink cannot
// hand the SSH Match rules an address that is gone a moment later) and has
// been written to the env file. We check the last-written value rather than
// in-memory state to avoid a race where the state manager has the real IP
// but the effects processor hasn't written it to the env file yet.
func (d *Daemon) isPublicIPKnown() bool {
	orch := GetStateOrchestrator()
	if orch == nil {
		return true // no orchestrator = no env file dependency
	}
	if !orch.PublicIPv4Settled() {
		return false
	}
	if !orch.HasEnvWriters() {
		// No env file dependency, check in-memory state
		state := orch.GetCurrentState()
		return state.PublicIPv4 != nil &&
			!state.PublicIPv4.Equal(net.ParseIP("0.0.0.0")) &&
			!state.PublicIPv4.Equal(net.ParseIP("169.254.0.0"))
	}
	ip := orch.LastWrittenPublicIPv4()
	return ip != "" && ip != "0.0.0.0" && ip != "169.254.0.0"
}

// autoConnectSettlePeriod is how long the public IP must have gone without
// switching straight from one usable address to another before an automatic
// connect goes ahead. A flapping uplink switches every few seconds and never
// reaches it; an ordinary network change passes through offline and is not a
// switch at all, so it connects as soon as the address is known.
const autoConnectSettlePeriod = 30 * time.Second

// isPublicIPStable reports whether an automatic connect may go ahead: the
// public IP is known (see isPublicIPKnown) and has not switched between
// usable addresses within autoConnectSettlePeriod. Manual connects do not
// use this; they get the bounded wait in waitForPublicIP so the user can
// always force an attempt.
func (d *Daemon) isPublicIPStable() bool {
	if !d.isPublicIPReady() {
		return false
	}
	var lastSwitch time.Time
	if d.publicIPLastSwitch != nil {
		lastSwitch = d.publicIPLastSwitch()
	} else if orch := GetStateOrchestrator(); orch != nil {
		lastSwitch = orch.PublicIPv4LastSwitch()
	}
	return lastSwitch.IsZero() || time.Since(lastSwitch) >= autoConnectSettlePeriod
}

// deferredConnectPollInterval is how often a deferred automatic connect
// re-checks whether the public IP has become stable.
const deferredConnectPollInterval = time.Second

// startTunnelWhenIPReady waits for the public IP to be stable, then starts the
// tunnel. This avoids starting tunnels before the env file has
// OVERSEER_PUBLIC_IP populated (SSH config depends on it), and sits out a
// flapping uplink instead of burning a slow, doomed ssh attempt on every flip.
// There is deliberately no timeout: the wait ends when the address settles,
// when the tunnel appears by another path, when the context that asked for
// the connect has moved on (that change has its own handler), or when the
// daemon stops. A connect that fails is retried, see autoConnectTunnel.
func (d *Daemon) startTunnelWhenIPReady(alias, ctx string) {
	slog.Info("Deferring tunnel until public IP is stable", "alias", alias, "context", ctx)
	d.autoConnectTunnel(alias, ctx, false)
}

// autoConnectTunnel brings up a tunnel on behalf of the context that asked
// for it, and keeps at it when the connect fails (the host may be rebooting,
// or the network not quite there yet): a failed attempt is retried with the
// same backoff and retry budget as a tunnel that dropped, see monitorTunnel.
// Without this a single failed attempt would leave the tunnel down until the
// next context change, and any other ssh client free to become ControlMaster
// for the alias in the meantime.
//
// While it waits to retry, the tunnel is listed as reconnecting (see
// scheduleAutoConnectRetry). retryScheduled tells it that the caller has
// already made an attempt that failed and scheduled the retry.
//
// Before every attempt it waits for the public IP to be stable and for the
// machine to be online. It stops when the tunnel is started or stopped by
// another path, when the context has moved on, or when the daemon stops.
func (d *Daemon) autoConnectTunnel(alias, ctx string, retryScheduled bool) {
	for {
		d.mu.Lock()
		tunnel, exists := d.tunnels[alias]
		d.mu.Unlock()

		if retryScheduled {
			// The entry is ours only while it is still waiting to retry: a
			// disconnect removes it, and a connect by another path replaces it.
			if !exists || !tunnel.awaitingRetry() {
				slog.Info("Tunnel was stopped or started by another path, aborting automatic connect",
					"alias", alias)
				return
			}
		} else if exists {
			// Abort if tunnel was started/stopped by another path while we waited
			slog.Debug("Tunnel appeared while waiting for IP, aborting deferred connect",
				"alias", alias)
			return
		}

		if current, _ := d.getContextStatusNew(); current != ctx {
			slog.Info("Context changed while waiting for IP, aborting deferred connect",
				"alias", alias, "requested_by", ctx, "current", current)
			if retryScheduled {
				d.mu.Lock()
				if t, exists := d.tunnels[alias]; exists && t.awaitingRetry() {
					delete(d.tunnels, alias)
				}
				d.mu.Unlock()
			}
			return
		}

		// An attempt made while offline is doomed and would only use up the
		// retry budget, so being offline is waited out like an unstable IP.
		orch := GetStateOrchestrator()
		online := orch == nil || orch.IsOnline()
		due := !retryScheduled || !time.Now().Before(tunnel.NextRetryTime)

		if due && online && d.isPublicIPStable() {
			slog.Info("Public IP now stable, starting deferred tunnel", "alias", alias)
			resp := d.startTunnel(alias, nil)
			failed := false
			for _, msg := range resp.Messages {
				if msg.Status == "ERROR" {
					failed = true
					slog.Error("Deferred tunnel failed to start",
						"alias", alias, "error", msg.Message)
				}
			}
			if !failed {
				return
			}

			// The retry count lives in the tunnel entry so that resetting
			// the retries gives a waiting tunnel a fresh budget too.
			retryCount, downSince := 0, time.Now()
			if retryScheduled {
				retryCount, downSince = tunnel.RetryCount, tunnel.DisconnectedTime
			}
			if !d.scheduleAutoConnectRetry(alias, retryCount, downSince) {
				return
			}
			retryScheduled = true
			continue
		}

		// Wake up for the retry when it is due, and otherwise often enough
		// to notice the address settling or the tunnel being taken away.
		wait := deferredConnectPollInterval
		if retryScheduled {
			if untilRetry := time.Until(tunnel.NextRetryTime); untilRetry > 0 && untilRetry < wait {
				wait = untilRetry
			}
		}

		select {
		case <-d.ctx.Done():
			slog.Debug("Daemon stopping, aborting deferred connect", "alias", alias)
			return
		case <-time.After(wait):
		}
	}
}

// scheduleAutoConnectRetry is called when an automatic connect has failed. It
// decides whether the tunnel gets another attempt, by the same rules as a
// tunnel that dropped (auto-reconnect enabled, retry budget not used up), and
// if so lists the tunnel as reconnecting with the time of its next attempt.
// retryCount is the number of retries already made, downSince the time of the
// first failure. Returns false when no retry is to be made.
func (d *Daemon) scheduleAutoConnectRetry(alias string, retryCount int, downSince time.Time) bool {
	maxRetries := core.Config.SSH.MaxRetries

	if !core.Config.SSH.ReconnectEnabled {
		slog.Info(fmt.Sprintf("Tunnel '%s' auto-reconnect disabled. Not reconnecting.", alias))
		return false
	}
	if retryCount >= maxRetries {
		slog.Info(fmt.Sprintf("Tunnel '%s' exceeded max retry attempts (%d). Giving up.", alias, maxRetries))
		if d.database != nil {
			details := fmt.Sprintf("Max retries (%d) exceeded", maxRetries)
			if err := d.database.LogTunnelEvent(alias, "max_retries_exceeded", details); err != nil {
				slog.Error("Failed to log max retries exceeded", "error", err)
			}
		}
		return false
	}

	backoff := calculateBackoff(retryCount)
	retryCount++
	now := time.Now()

	d.mu.Lock()
	if _, exists := d.tunnels[alias]; exists {
		// Another path connected the tunnel in the meantime.
		d.mu.Unlock()
		return false
	}
	d.tunnels[alias] = Tunnel{
		Hostname:         alias,
		StartDate:        downSince,
		DisconnectedTime: downSince,
		RetryCount:       retryCount,
		LastRetryTime:    now,
		AutoReconnect:    true,
		State:            StateReconnecting,
		NextRetryTime:    now.Add(backoff),
	}
	d.mu.Unlock()

	slog.Info(fmt.Sprintf("Tunnel '%s' will reconnect in %v (attempt %d/%d)",
		alias, backoff, retryCount, maxRetries))
	return true
}

// waitUntilOnline holds a tunnel monitor while the machine is offline. It
// returns true once the machine is online again and the public IP is stable
// (the SSH Match rules depend on it), so the monitor can go on to reconnect.
// It returns false when the monitor has nothing left to do: the tunnel was
// stopped or replaced meanwhile (stillOurs is given the current entry and
// tells whether it is the one being monitored), or the daemon is stopping.
// Must be called without d.mu held.
func (d *Daemon) waitUntilOnline(alias string, stillOurs func(Tunnel) bool) bool {
	for {
		select {
		case <-d.ctx.Done():
			return false
		case <-time.After(deferredConnectPollInterval):
		}

		d.mu.Lock()
		tunnel, exists := d.tunnels[alias]
		d.mu.Unlock()
		if !exists || !stillOurs(tunnel) {
			return false
		}

		if d.checkOnlineStatus() && d.isPublicIPStable() {
			slog.Info(fmt.Sprintf("Tunnel '%s' back online, resuming reconnection", alias))
			return true
		}
	}
}

// monitorTunnel watches a tunnel process and handles reconnection with exponential backoff
func (d *Daemon) monitorTunnel(alias string) {
monitor:
	for {
		// Wait for the current process to exit
		d.mu.Lock()
		tunnel, exists := d.tunnels[alias]
		if !exists {
			d.mu.Unlock()
			return // Tunnel was manually stopped
		}
		cmd := tunnel.Cmd
		if cmd == nil {
			// Previous Start() failed, leaving Cmd nil - clean up and exit
			slog.Warn("Tunnel has nil Cmd, cleaning up", "alias", alias)
			delete(d.tunnels, alias)
			d.mu.Unlock()
			return
		}
		d.mu.Unlock()

		waitErr := cmd.Wait()

		d.mu.Lock()
		tunnel, exists = d.tunnels[alias]
		if !exists {
			d.mu.Unlock()
			return // Tunnel was manually stopped while we were waiting
		}

		// Check if this is still the same tunnel we were monitoring
		// (tunnel may have been replaced by a rapid disconnect/connect cycle)
		if tunnel.Cmd != cmd {
			d.mu.Unlock()
			return // Tunnel was replaced, new monitorTunnel goroutine is watching it
		}

		// Log the exit
		if waitErr != nil {
			slog.Info(fmt.Sprintf("Tunnel process for '%s' exited with an error: %v", alias, waitErr))
		} else {
			slog.Info(fmt.Sprintf("Tunnel process for '%s' exited successfully.", alias))
		}

		// Log to database
		exitDetails := ""
		if waitErr != nil {
			exitDetails = fmt.Sprintf("Error: %v", waitErr)
		}
		slog.Debug("Recording tunnel disconnect event",
			"alias", alias,
			"pid", tunnel.Pid,
			"exit_details", exitDetails,
			"database_available", d.database != nil)
		if d.database != nil {
			if err := d.database.LogTunnelEvent(alias, "disconnect", exitDetails); err != nil {
				slog.Error("Failed to log tunnel disconnect", "error", err)
			}
		}

		// Update state to disconnected
		tunnel.State = StateDisconnected
		tunnel.DisconnectedTime = time.Now()
		d.tunnels[alias] = tunnel

		// Get max retries from config
		maxRetries := core.Config.SSH.MaxRetries

		// Check if auto-reconnect is enabled and we haven't exceeded max retries
		if !tunnel.AutoReconnect || tunnel.RetryCount >= maxRetries {
			// Clean up and don't reconnect
			if tunnel.AskpassToken != "" {
				delete(d.askpassTokens, tunnel.AskpassToken)
			}
			delete(d.tunnels, alias)

			if tunnel.RetryCount >= maxRetries {
				slog.Info(fmt.Sprintf("Tunnel '%s' exceeded max retry attempts (%d). Giving up.", alias, maxRetries))

				// Log to database
				if d.database != nil {
					details := fmt.Sprintf("Max retries (%d) exceeded", maxRetries)
					if err := d.database.LogTunnelEvent(alias, "max_retries_exceeded", details); err != nil {
						slog.Error("Failed to log max retries exceeded", "error", err)
					}
				}
			} else {
				slog.Info(fmt.Sprintf("Tunnel '%s' auto-reconnect disabled. Not reconnecting.", alias))
			}

			d.mu.Unlock()
			return
		}

		// Wait for wake grace period if suppressed (just woke from sleep)
		if orch := GetStateOrchestrator(); orch != nil && orch.IsSuppressed() {
			slog.Info(fmt.Sprintf("Tunnel '%s' waiting for wake grace period", alias))
			d.mu.Unlock()
			// Wait until no longer suppressed (check every second)
			for orch.IsSuppressed() {
				time.Sleep(1 * time.Second)
			}
			d.mu.Lock()
			// Re-check tunnel still exists
			tunnel, exists = d.tunnels[alias]
			if !exists {
				d.mu.Unlock()
				return
			}
		}

		// Check if we're online before attempting reconnection. An attempt
		// made while offline is doomed and would only use up the retry
		// budget, so the tunnel stays listed as disconnected and this monitor
		// waits until the machine is back online.
		isOnline := d.checkOnlineStatus()
		if !isOnline {
			slog.Info(fmt.Sprintf("Tunnel '%s' not reconnecting - currently offline (will retry when back online)", alias))
			d.mu.Unlock()
			if !d.waitUntilOnline(alias, func(t Tunnel) bool { return t.Cmd == cmd }) {
				return
			}
			d.mu.Lock()
			tunnel, exists = d.tunnels[alias]
			if !exists || tunnel.Cmd != cmd {
				d.mu.Unlock()
				return
			}
		}

		// Calculate backoff delay
		backoff := calculateBackoff(tunnel.RetryCount)
		tunnel.RetryCount++
		tunnel.LastRetryTime = time.Now()
		tunnel.State = StateReconnecting
		tunnel.NextRetryTime = time.Now().Add(backoff)

		slog.Info(fmt.Sprintf("Tunnel '%s' will reconnect in %v (attempt %d/%d)",
			alias, backoff, tunnel.RetryCount, maxRetries))

		// Clean up old askpass token
		if tunnel.AskpassToken != "" {
			delete(d.askpassTokens, tunnel.AskpassToken)
			tunnel.AskpassToken = ""
		}

		// Update tunnel with new retry count and state
		d.tunnels[alias] = tunnel
		d.mu.Unlock()

		// Wait for backoff period (outside the lock)
		time.Sleep(backoff)

		// Attempt to reconnect
		slog.Info(fmt.Sprintf("Attempting to reconnect tunnel '%s' (attempt %d/%d)",
			alias, tunnel.RetryCount, maxRetries))

		d.mu.Lock()
		// Check again if tunnel still exists (might have been manually stopped during backoff)
		tunnel, exists = d.tunnels[alias]
		if !exists {
			d.mu.Unlock()
			return
		}

		// Check if tunnel was replaced during backoff (e.g., by a context change
		// that disconnected and reconnected the tunnel while we were sleeping)
		if tunnel.Cmd != cmd {
			slog.Info("Tunnel was replaced during reconnect backoff, aborting",
				"alias", alias)
			d.mu.Unlock()
			return
		}

		// Check again if we're still online (might have gone offline during backoff)
		// If offline, hold this reconnect attempt until the machine is back online
		if !d.checkOnlineStatus() {
			slog.Info(fmt.Sprintf("Tunnel '%s' reconnection on hold - went offline during backoff (will retry when back online)", alias))
			d.mu.Unlock()
			if !d.waitUntilOnline(alias, func(t Tunnel) bool { return t.Cmd == cmd }) {
				return
			}
			d.mu.Lock()
			tunnel, exists = d.tunnels[alias]
			if !exists || tunnel.Cmd != cmd {
				d.mu.Unlock()
				return
			}
		}

		// Check if a password is stored for this alias
		hasPassword := keyring.HasPassword(alias)

		// reconnectEnv mirrors what buildReconnectCmd merged into the
		// command env, so we can pass it to reportConnectFailure on
		// verification failure for accurate diagnostics.
		reconnectEnv := make(map[string]string)
		if orch := GetStateOrchestrator(); orch != nil {
			for k, v := range orch.BuildSSHEnv() {
				reconnectEnv[k] = v
			}
		}
		for k, v := range tunnel.Environment {
			reconnectEnv[k] = v
		}

		// When the tunnel dropped, the clients multiplexed through it lost
		// their master and reconnect on their own; one of them becomes the
		// new ControlMaster for this alias within a second or two. A
		// reconnect is non-interactive, so like startTunnel it always evicts
		// that master, immediately before spawning, and when another client
		// takes the alias before our ssh has authenticated it evicts that one
		// too and spawns again, up to muxEvictAttempts times. Losing that
		// race is retried here rather than counted as a failed attempt, so
		// it neither consumes a retry nor grows the backoff. d.mu is held at
		// the top of every pass and released before verification.
		var newCmd *exec.Cmd
		for muxAttempt := 1; ; muxAttempt++ {
			if pid, alive, checkErr := checkMuxMaster(alias, d.sshConfigFile); checkErr == nil && alive {
				slog.Info("Evicting existing SSH ControlMaster before reconnect", "alias", alias, "pid", pid)
				evictMuxMaster(alias, d.sshConfigFile)
			}

			newCmd = d.buildReconnectCmd(alias, tunnel.Environment)

			// Capture stderr to monitor connection status
			stderrPipe, err := newCmd.StderrPipe()
			if err != nil {
				slog.Error(fmt.Sprintf("Failed to create stderr pipe for reconnection: %v", err))
				delete(d.tunnels, alias)
				d.mu.Unlock()
				return
			}

			var token string
			if hasPassword {
				token, err = keyring.ConfigureSSHAskpass(newCmd, alias)
				if err != nil {
					slog.Error(fmt.Sprintf("Failed to configure askpass for reconnection: %v", err))
					delete(d.tunnels, alias)
					d.mu.Unlock()
					return
				}
				d.askpassTokens[token] = alias
			}

			err = newCmd.Start()
			if err != nil {
				if token != "" {
					delete(d.askpassTokens, token)
				}
				slog.Error(fmt.Sprintf("Failed to launch SSH process for reconnection: %v", err))
				// Continue the loop to retry again
				tunnel.Cmd = nil // Mark as failed
				d.tunnels[alias] = tunnel
				d.mu.Unlock()
				continue monitor
			}

			// Update tunnel info
			tunnel.Pid = newCmd.Process.Pid
			tunnel.Cmd = newCmd
			tunnel.AskpassToken = token
			tunnel.State = StateReconnecting // Still reconnecting until verified
			d.tunnels[alias] = tunnel

			slog.Info(fmt.Sprintf("Reconnection attempt started for '%s' (PID %d)", alias, newCmd.Process.Pid))
			d.mu.Unlock()

			// Wait for connection verification
			connectionResult := make(chan error, 1)
			go d.verifyConnection(stderrPipe, alias, connectionResult, nil)

			err = <-connectionResult
			if err == nil {
				break
			}

			// Lost the race for the ControlMaster: a master that is not our
			// process now holds this alias. Clean up our ssh and go round again.
			if muxAttempt < muxEvictAttempts {
				if pid, alive, checkErr := checkMuxMaster(alias, d.sshConfigFile); checkErr == nil && alive && pid != newCmd.Process.Pid {
					slog.Warn(fmt.Sprintf("Tunnel '%s' lost its ControlMaster to pid %d while reconnecting (%v); evicting it and retrying (attempt %d/%d)...",
						alias, pid, err, muxAttempt+1, muxEvictAttempts))
					newCmd.Process.Kill()

					d.mu.Lock()
					if t, exists := d.tunnels[alias]; !exists || t.Cmd != newCmd {
						slog.Info("Tunnel was replaced during reconnect verification, aborting",
							"alias", alias)
						d.mu.Unlock()
						return
					}
					if token != "" {
						delete(d.askpassTokens, token)
					}
					continue
				}
			}

			// Port-conflict diagnostics (slog only — no client stream on reconnect).
			d.reportConnectFailure(alias, reconnectEnv, err, nil)

			// Log to database
			if d.database != nil {
				details := fmt.Sprintf("Attempt %d failed: %v", tunnel.RetryCount, err)
				if dbErr := d.database.LogTunnelEvent(alias, "reconnect_failed", details); dbErr != nil {
					slog.Error("Failed to log reconnection failure", "error", dbErr)
				}
			}

			// Kill the failed reconnection process directly
			newCmd.Process.Kill()

			// Check if tunnel was replaced during verification (e.g., by a context change)
			d.mu.Lock()
			if t, exists := d.tunnels[alias]; !exists || t.Cmd != newCmd {
				slog.Info("Tunnel was replaced during reconnect verification, aborting",
					"alias", alias)
				d.mu.Unlock()
				return
			}
			d.mu.Unlock()
			continue monitor
		}

		// Success! Reset retry count, update state, reset connection time, and increment total reconnects
		slog.Info(fmt.Sprintf("Tunnel '%s' reconnected successfully.", alias))

		d.mu.Lock()
		// Check if tunnel was replaced during verification (e.g., by a context change)
		if t, exists := d.tunnels[alias]; !exists || t.Cmd != newCmd {
			// Our tunnel was replaced - kill our process to avoid orphaning it
			slog.Info("Tunnel was replaced during reconnect verification, killing orphaned process",
				"alias", alias,
				"pid", newCmd.Process.Pid)
			newCmd.Process.Kill()
			d.mu.Unlock()
			return
		}

		// Log to database
		if d.database != nil {
			currentTunnel := d.tunnels[alias]
			details := fmt.Sprintf("PID: %d, Total reconnects: %d", newCmd.Process.Pid, currentTunnel.TotalReconnects+1)
			if err := d.database.LogTunnelEvent(alias, "reconnect", details); err != nil {
				slog.Error("Failed to log tunnel reconnect event", "error", err)
			}
		}

		if t, exists := d.tunnels[alias]; exists {
			t.RetryCount = 0
			t.State = StateConnected
			t.NextRetryTime = time.Time{}    // Clear next retry time
			t.LastConnectedTime = time.Now() // Reset age to 0
			t.TotalReconnects++              // Increment stability counter
			d.tunnels[alias] = t
		}
		d.mu.Unlock()

		// Trigger context check after successful SSH reconnection
		// Trigger state check after SSH reconnect
		if stateOrchestrator != nil {
			stateOrchestrator.TriggerCheck("ssh_reconnect")
		}

		// Continue monitoring this tunnel (loop back to Wait())
	}
}

// buildReconnectCmd builds an unstarted *exec.Cmd for a tunnel reconnection.
// Routes through buildTunnelSSHArgs so the reconnect path inherits the same
// ssh options as the initial connect — most notably ControlPersist=no, whose
// absence in an earlier inline duplicate caused live reconnects to fork the
// mux master into the background and orphan PIDs to the daemon.
//
// tunnelEnv is the stored Environment from the live Tunnel struct; it gets
// merged on top of the current state orchestrator's SSH env so reconnected
// processes see fresh context/location variables. The caller is responsible
// for askpass token wiring and stderr pipe setup — those have side effects
// on the daemon that don't belong in a Cmd builder.
func (d *Daemon) buildReconnectCmd(alias string, tunnelEnv map[string]string) *exec.Cmd {
	sshArgs := buildTunnelSSHArgs(alias, d.sshConfigFile,
		core.Config.SSH.ServerAliveInterval, core.Config.SSH.ServerAliveCountMax)

	cmd := exec.Command("ssh", sshArgs...)
	cmd.Env = os.Environ()

	reconnectEnv := make(map[string]string)
	if orch := GetStateOrchestrator(); orch != nil {
		for k, v := range orch.BuildSSHEnv() {
			reconnectEnv[k] = v
		}
	}
	for k, v := range tunnelEnv {
		reconnectEnv[k] = v
	}
	for k, v := range reconnectEnv {
		cmd.Env = append(cmd.Env, k+"="+v)
	}

	// Make tunnel process independent — survives daemon death for hot reload.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}

	return cmd
}

// buildTunnelSSHArgs builds the argument vector for a tunnel's `ssh` invocation.
//
// ControlPersist=no is forced so that even when the user's ssh config has
// `ControlMaster auto` + `ControlPersist <n>`, our ssh process does not
// detach-fork into the background (which would leave us tracking the wrong
// PID). The mux master socket is still set up before the fork decision, so
// interactive sessions, scp, and rsync still multiplex over our live tunnel —
// overseer just owns the mux for the tunnel's lifetime.
func buildTunnelSSHArgs(alias, sshConfigFile string, aliveInterval, aliveCountMax int) []string {
	args := []string{
		alias, "-N",
		"-o", "IgnoreUnknown=overseer-daemon",
		"-o", "overseer-daemon=" + core.ProcessTag(),
		"-o", "ExitOnForwardFailure=yes",
		"-o", "ControlPersist=no",
		"-v",
	}

	if sshConfigFile != "" {
		args = append([]string{"-F", sshConfigFile}, args...)
	}

	if aliveInterval > 0 {
		args = append(args,
			"-o", fmt.Sprintf("ServerAliveInterval=%d", aliveInterval),
			"-o", fmt.Sprintf("ServerAliveCountMax=%d", aliveCountMax))
	}

	return args
}

// resolveJumpChain uses `ssh -G` to resolve the ProxyJump chain for an alias.
// Returns a slice of "hostname:port" strings representing each hop in order
// (first jump host first, final destination last).
// Returns nil if there is no ProxyJump (direct connection).
// sshHostInfo holds the fields of interest from `ssh -G <alias>`.
type sshHostInfo struct {
	hostname    string
	port        string
	proxyJump   string
	controlPath string // Expanded ControlPath ("" when none)
}

// querySSHHost runs `ssh -G` for an alias (optionally with -F for a custom
// config and extra environment for Match exec rules) and returns the resolved
// fields. Returns a zero value when ssh fails.
func querySSHHost(alias string, env map[string]string, sshConfigFile string) sshHostInfo {
	args := []string{"-G"}
	if sshConfigFile != "" {
		args = append(args, "-F", sshConfigFile)
	}
	args = append(args, alias)
	cmd := exec.Command("ssh", args...)
	if len(env) > 0 {
		cmd.Env = os.Environ()
		for k, v := range env {
			cmd.Env = append(cmd.Env, k+"="+v)
		}
	}
	out, err := cmd.Output()
	if err != nil {
		return sshHostInfo{}
	}

	var info sshHostInfo
	for _, line := range strings.Split(string(out), "\n") {
		parts := strings.SplitN(strings.TrimSpace(line), " ", 2)
		if len(parts) != 2 {
			continue
		}
		switch parts[0] {
		case "hostname":
			info.hostname = parts[1]
		case "port":
			info.port = parts[1]
		case "proxyjump":
			info.proxyJump = parts[1]
		case "controlpath":
			if parts[1] != "none" {
				info.controlPath = parts[1]
			}
		}
	}
	return info
}

// resolveControlPath returns the expanded ControlMaster socket path ssh would
// use for an alias, or "" when multiplexing is off or ssh -G fails.
func resolveControlPath(alias string, env map[string]string, sshConfigFile string) string {
	return querySSHHost(alias, env, sshConfigFile).controlPath
}

func resolveJumpChain(alias string, env map[string]string, sshConfigFile string) []string {
	resolve := func(a string) sshHostInfo {
		return querySSHHost(a, env, sshConfigFile)
	}

	// Resolve the destination
	destInfo := resolve(alias)
	if destInfo.hostname == "" {
		return nil
	}

	if destInfo.proxyJump == "" || destInfo.proxyJump == "none" {
		return nil // Direct connection, no chain
	}

	// Walk the ProxyJump chain recursively.
	// Each hop may itself have a ProxyJump, or the ProxyJump may be comma-separated.
	var chain []string
	seen := make(map[string]bool)

	var walk func(proxyJump string)
	walk = func(proxyJump string) {
		for _, hop := range strings.Split(proxyJump, ",") {
			hop = strings.TrimSpace(hop)
			if hop == "" || hop == "none" || seen[hop] {
				continue
			}
			seen[hop] = true

			info := resolve(hop)
			if info.hostname == "" {
				continue
			}

			// Resolve upstream jumps first (so they appear earlier in chain)
			if info.proxyJump != "" && info.proxyJump != "none" {
				walk(info.proxyJump)
			}

			chain = append(chain, net.JoinHostPort(info.hostname, info.port))
		}
	}

	walk(destInfo.proxyJump)

	// Add the destination as the last hop
	chain = append(chain, net.JoinHostPort(destInfo.hostname, destInfo.port))

	return chain
}

// verifyConnection monitors SSH stderr output to detect connection success or failure
var authenticatedToRe = regexp.MustCompile(`Authenticated to \S+ \(\[([^\]]+)\]:(\d+)\)`)
var authenticatingToRe = regexp.MustCompile(`Authenticating to (.+):(\d+) as '`)

// Matches the identity SSH offers or gets accepted for publickey auth. The
// identity is the key filename (or the key comment for agent keys, which may
// contain spaces), followed by the key type and fingerprint:
//   "Offering public key: <identity> <TYPE> <fingerprint> [explicit] [authenticator] [agent]"
//   "Server accepts key: <identity> <TYPE> <fingerprint> [explicit] [authenticator] [agent]"
// A private key without a matching .pub file is signed with directly and only
// logs "Trying private key: <identity>".
var offeredKeyRe = regexp.MustCompile(`(?:Offering public key|Server accepts key): (.+) (?:RSA|DSA|ECDSA|ED25519|XMSS)(?:-SK)?(?:-CERT)? \S+`)
var tryingPrivateKeyRe = regexp.MustCompile(`Trying private key: (.+)$`)

// Matches the ControlMaster socket ssh probes before connecting:
//   "auto-mux: Trying existing master at '<path>'"
var muxMasterRe = regexp.MustCompile(`Trying existing master at '([^']+)'`)

// Matches the authentication method SSH reports on success. Older OpenSSH
// logs it as "Authentication succeeded (password)."; newer releases put it on
// the "Authenticated to" line as 'using "password"'.
var authMethodRe = regexp.MustCompile(`Authentication succeeded \(([^)]+)\)|using "([^"]+)"`)

// parseAuthMethod returns the authentication method named on an
// authentication line, or "" when the line doesn't name one.
func parseAuthMethod(line string) string {
	matches := authMethodRe.FindStringSubmatch(line)
	if len(matches) != 3 {
		return ""
	}
	if matches[1] != "" {
		return matches[1]
	}
	return matches[2]
}

// sshOutputTailLines is how many of ssh's own stderr lines (its messages, not
// the -v debug trace) are kept to explain a failed connect.
const sshOutputTailLines = 5

// sshOutputTail remembers the last few lines ssh printed on its own behalf,
// such as "Could not resolve hostname" or "Connection reset by peer".
type sshOutputTail []string

func (t *sshOutputTail) add(line string) {
	if line == "" || strings.HasPrefix(line, "debug") {
		return
	}
	*t = append(*t, line)
	if len(*t) > sshOutputTailLines {
		*t = (*t)[len(*t)-sshOutputTailLines:]
	}
}

// explain returns reason, followed by what ssh said if it said anything.
func (t sshOutputTail) explain(reason string) error {
	if len(t) == 0 {
		return errors.New(reason)
	}
	return fmt.Errorf("%s (ssh: %s)", reason, strings.Join(t, " | "))
}

// verifyConnection reads ssh's stderr until the tunnel is up or ssh has
// failed, and reports which on result. onLine, if set, receives every line
// up to and including the one that settles it, so a client waiting on the
// connect can watch ssh work instead of a silent pause; nothing is forwarded
// after that, since the client has moved on by then.
func (d *Daemon) verifyConnection(stderr io.ReadCloser, alias string, result chan<- error, onLine func(string)) {
	// Keep ssh's own words so a failure can say what ssh said, not just that
	// it died. Without this the only trace of a failed connect is a debug
	// line in the daemon's stderr, which is gone by the time anyone looks.
	var tail sshOutputTail

	defer func() {
		// Ensure we always send a result, even if we exit unexpectedly
		select {
		case result <- tail.explain("SSH process terminated unexpectedly"):
		default:
			// Channel already has a value, nothing to do
		}
	}()

	scanner := bufio.NewScanner(stderr)
	authenticated := false
	verified := false
	var lastAuthenticatingTo string // host:port from "Authenticating to" line (for proxy hops)
	var lastOfferedKey string       // identity from the most recent key offer/acceptance line
	var hopAuths []HopAuth          // one entry per authenticated hop, in connection order
	hopOpen := false                // last hopAuths entry came from "Authentication succeeded" and awaits its "Authenticated to" line
	var lastMuxMaster string        // socket path from the most recent "auto-mux: Trying existing master" line

	for scanner.Scan() {
		line := scanner.Text()
		slog.Debug(fmt.Sprintf("[%s] SSH: %s", alias, line))
		tail.add(line)
		if onLine != nil && !verified {
			onLine(line)
		}

		// Track "Authenticating to host:port as 'user'" — gives us host:port for proxy
		// hops where "Authenticated to" only says "(via proxy)" without IP:port.
		if matches := authenticatingToRe.FindStringSubmatch(line); len(matches) == 3 {
			lastAuthenticatingTo = matches[1] + ":" + matches[2]
		}

		// Track ControlMaster reuse. Every ssh in the chain probes its own
		// socket first ("Trying existing master"); only a hop that then gets
		// a session from that master ("mux_client_request_...: master
		// session id") actually went through one, and such a hop never
		// authenticates, so record it here. (A master serving someone else
		// logs "multiplexing control connection" — that is not a hop.)
		if matches := muxMasterRe.FindStringSubmatch(line); len(matches) == 2 {
			lastMuxMaster = matches[1]
		} else if strings.Contains(line, "mux_client_request_") && strings.Contains(line, "master session id") {
			hopAuths = append(hopAuths, HopAuth{Reused: true, ControlPath: lastMuxMaster})
			d.mu.Lock()
			t, exists := d.tunnels[alias]
			if exists {
				t.HopAuths = append([]HopAuth(nil), hopAuths...)
				d.tunnels[alias] = t
			}
			d.mu.Unlock()
			// A hop through a master on this tunnel's own ControlPath is not
			// a jump host being reused: it is the tunnel itself riding on
			// someone else's connection. Such a slave never authenticates and
			// never prints the lines below, and its forwards die with that
			// master, so fail now instead of waiting on it forever.
			if exists && lastMuxMaster != "" && lastMuxMaster == t.ControlPath {
				result <- fmt.Errorf("joined an existing SSH ControlMaster at %s instead of opening its own connection", lastMuxMaster)
				return
			}
			lastMuxMaster = ""
		}

		// Track the key being tried. Rejected keys are followed by another
		// offer, so the last one seen before "Authentication succeeded" is
		// the key that was actually used.
		if matches := offeredKeyRe.FindStringSubmatch(line); len(matches) == 2 {
			lastOfferedKey = matches[1]
		} else if matches := tryingPrivateKeyRe.FindStringSubmatch(line); len(matches) == 2 {
			lastOfferedKey = matches[1]
		}

		// Track authentication completion, resolve the destination host and
		// record how each hop authenticated. This runs even after
		// verification: with ProxyJump the jump host's session opens (which
		// is what verifies the tunnel) before the destination authenticates.
		if strings.Contains(line, "Authentication succeeded") ||
			strings.Contains(line, "Authenticated to") {
			authenticated = true

			// Extract ResolvedHost from the "Authenticated to" line.
			// Direct connections: "Authenticated to host ([IP]:port)" — use IP:port.
			// Proxy connections:  "Authenticated to host (via proxy)" — use host:port
			// from the prior "Authenticating to host:port" line.
			var resolvedHost string
			if matches := authenticatedToRe.FindStringSubmatch(line); len(matches) == 3 {
				resolvedHost = matches[1] + ":" + matches[2]
			} else if lastAuthenticatingTo != "" {
				resolvedHost = lastAuthenticatingTo
			}

			// The identity only applies to publickey auth. When another
			// method succeeded (e.g. password after keys were rejected),
			// drop the offered key so it isn't reported as in use. Lines
			// that don't name a method leave the offered key in place.
			authMethod := parseAuthMethod(line)
			identity := lastOfferedKey
			if authMethod != "" && authMethod != "publickey" {
				identity = ""
			}

			// Older OpenSSH logs "Authentication succeeded (method)."
			// followed by "Authenticated to ..." for the same hop; newer
			// releases only log the latter. Start a hop on whichever comes
			// first and let a following "Authenticated to" close it.
			if strings.Contains(line, "Authentication succeeded") {
				hopAuths = append(hopAuths, HopAuth{Identity: identity, Method: authMethod})
				hopOpen = true
			} else if hopOpen {
				hopOpen = false
			} else {
				hopAuths = append(hopAuths, HopAuth{Identity: identity, Method: authMethod})
			}

			d.mu.Lock()
			if t, exists := d.tunnels[alias]; exists {
				if resolvedHost != "" {
					t.ResolvedHost = resolvedHost
				}
				t.HopAuths = append([]HopAuth(nil), hopAuths...)
				d.tunnels[alias] = t
			}
			d.mu.Unlock()
			lastAuthenticatingTo = ""
			lastOfferedKey = ""
			// Don't return yet - we need to wait for the session to be established
		}

		// After verification, keep reading to drain stderr and prevent pipe buffer deadlock.
		// If we stop reading, SSH's stderr pipe buffer fills up (~64KB) and the SSH process
		// blocks on write(), freezing the tunnel and all multiplexed connections.
		if verified {
			continue
		}

		// Look for success indicators - session fully established
		// For -N (no command), look for "pledge: network" or "Entering interactive session"
		if authenticated && (strings.Contains(line, "Entering interactive session") ||
			strings.Contains(line, "pledge: network")) {
			result <- nil
			verified = true
			continue
		}

		// Look for failure indicators
		if strings.Contains(line, "Permission denied") {
			result <- tail.explain("authentication failed")
			return
		}
		// A network error on a debug line is a step ssh recovers from on its
		// own: an unreachable agent socket, or one address of a multi-homed
		// host before it tries the next. The fatal form is ssh's own
		// "connect to host ...: <error>", which carries no debug prefix.
		if strings.Contains(line, "Connection refused") && !strings.HasPrefix(line, "debug") {
			result <- tail.explain("connection refused")
			return
		}
		if strings.Contains(line, "No route to host") && !strings.HasPrefix(line, "debug") {
			result <- tail.explain("no route to host")
			return
		}
		if strings.Contains(line, "Connection timed out") && !strings.HasPrefix(line, "debug") {
			result <- tail.explain("connection timed out")
			return
		}
		if strings.Contains(line, "Could not resolve hostname") {
			result <- tail.explain("could not resolve hostname")
			return
		}
		if strings.Contains(line, "Host key verification failed") {
			result <- tail.explain("host key verification failed")
			return
		}
		if strings.Contains(line, "Too many authentication failures") {
			result <- tail.explain("too many authentication failures")
			return
		}
	}

	if err := scanner.Err(); err != nil {
		slog.Debug(fmt.Sprintf("[%s] Error reading SSH output: %v", alias, err))
	}
}

// gracefulTerminate sends SIGTERM first, waits for graceful exit, then falls back to SIGKILL.
// Returns nil if process terminated gracefully, or the kill error if force kill was needed.
// Note: Uses Signal(0) polling instead of Wait() because Wait() only works for child processes,
// and our SSH tunnels run in separate sessions (Setsid: true) which may not be direct children.
func gracefulTerminate(process *os.Process, timeout time.Duration, label string) error {
	// Send SIGTERM for graceful shutdown
	if err := process.Signal(syscall.SIGTERM); err != nil {
		// Process may have already exited
		if err == os.ErrProcessDone {
			return nil
		}
		// Fall back to kill if we can't send SIGTERM
		slog.Warn(fmt.Sprintf("Failed to send SIGTERM to %s, forcing kill", label), "error", err)
		return process.Kill()
	}

	// Poll for process death using Signal(0) instead of Wait()
	// Wait() only works for direct child processes, but our SSH processes
	// run in separate sessions (Setsid: true) and may be orphaned/adopted
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if err := process.Signal(syscall.Signal(0)); err != nil {
			// Process is dead (ESRCH or similar)
			slog.Info(fmt.Sprintf("Process %s terminated gracefully", label))
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}

	// Timeout - force kill
	slog.Warn(fmt.Sprintf("Process %s did not exit within %v, forcing kill", label, timeout))
	if err := process.Kill(); err != nil {
		if err == os.ErrProcessDone {
			return nil
		}
		return err
	}

	// Verify kill succeeded
	time.Sleep(100 * time.Millisecond)
	if err := process.Signal(syscall.Signal(0)); err == nil {
		slog.Error(fmt.Sprintf("Process %s survived SIGKILL", label))
		return fmt.Errorf("process survived SIGKILL")
	}

	return nil
}

func (d *Daemon) stopTunnel(alias string, forReconnect bool) Response {
	d.mu.Lock()
	defer d.mu.Unlock()

	response := Response{}

	tunnel, exists := d.tunnels[alias]
	if !exists {
		response.AddMessage(fmt.Sprintf("Tunnel '%s' is not running.", alias), "ERROR")
		return response
	}

	// Gracefully terminate the tunnel process - handle both normal and adopted tunnels
	const gracefulTimeout = 5 * time.Second
	var killErr error
	if tunnel.Cmd != nil && tunnel.Cmd.Process != nil {
		// Normal tunnel spawned by this daemon
		killErr = gracefulTerminate(tunnel.Cmd.Process, gracefulTimeout, alias)
	} else if tunnel.Pid > 0 {
		// Adopted tunnel from hot reload - terminate by PID
		process, err := os.FindProcess(tunnel.Pid)
		if err != nil {
			killErr = err
		} else {
			killErr = gracefulTerminate(process, gracefulTimeout, alias)
		}
	} else if tunnel.awaitingRetry() {
		// Waiting to retry a failed automatic connect: there is no process
		// to terminate, and removing the entry below cancels the retry.
	} else {
		killErr = fmt.Errorf("tunnel has no process reference")
	}

	if killErr != nil {
		// Even if killing fails, we should clean up the map and token
		if tunnel.AskpassToken != "" {
			delete(d.askpassTokens, tunnel.AskpassToken)
		}
		delete(d.tunnels, alias)
		response.AddMessage(fmt.Sprintf("Failed to kill process for '%s': %v", alias, killErr), "ERROR")
		return response
	}

	// Clean up askpass token
	if tunnel.AskpassToken != "" {
		delete(d.askpassTokens, tunnel.AskpassToken)
	}
	delete(d.tunnels, alias)
	slog.Info(fmt.Sprintf("Stopped tunnel for '%s'.", alias))

	// Log to database
	if d.database != nil {
		if err := d.database.LogTunnelEvent(alias, "manual_disconnect", ""); err != nil {
			slog.Error("Failed to log tunnel manual stop", "error", err)
		}
	}

	// Stop companion scripts unless this is for a reconnect
	if !forReconnect {
		// Permanent stop - stop companions
		d.companionMgr.StopCompanions(alias)
	} else {
		// For reconnect, companions stay in the map but clear history
		// to prevent showing stale output on reattach
		d.companionMgr.ClearCompanionHistory(alias)
	}

	response.AddMessage(fmt.Sprintf("Tunnel process for '%s' stopped.", alias), "INFO")
	return response
}

type DaemonStatus struct {
	Hostname          string      `json:"hostname"`
	Pid               int         `json:"pid"`
	StartDate         string      `json:"start_date"`                  // Original tunnel creation time
	LastConnectedTime string      `json:"last_connected_time"`         // Time of last successful connection
	DisconnectedTime  string      `json:"disconnected_time,omitempty"` // Time when connection was lost
	RetryCount        int         `json:"retry_count,omitempty"`
	TotalReconnects   int         `json:"total_reconnects"` // Total successful reconnections
	AutoReconnect     bool        `json:"auto_reconnect"`
	State             TunnelState `json:"state"`
	NextRetry         string      `json:"next_retry,omitempty"` // ISO 8601 format
	Environment       map[string]string `json:"environment,omitempty"`
	ResolvedHost      string            `json:"resolved_host,omitempty"`
	JumpChain         []string    `json:"jump_chain,omitempty"`
	HopAuths          []HopAuth   `json:"hop_auths,omitempty"` // How each hop authenticated, jump hosts first, destination last
}

func (d *Daemon) getStatus() Response {
	// Adopt any stranded overseer-tagged ssh processes before we report state
	// so the status tree shows them. Must run unlocked because adoptTunnel
	// takes d.mu itself.
	adoptedOrphans := d.adoptOrphanedSSHProcesses()

	d.mu.Lock()
	defer d.mu.Unlock()

	// Build statuses json
	statuses := []DaemonStatus{}
	response := Response{}

	for _, alias := range adoptedOrphans {
		response.AddMessage(
			fmt.Sprintf("Adopted existing tunnel '%s' from a previous daemon", alias),
			"INFO",
		)
	}

	// No tunnels
	if len(d.tunnels) == 0 {
		response.AddMessage("No tunnels found", "WARN")
		response.AddData(statuses)
		return response
	}

	// Tunnels that own a ControlMaster socket, so hops of other tunnels that
	// reused it can report how the master authenticated.
	masters := make(map[string]Tunnel)
	for _, tunnel := range d.tunnels {
		if tunnel.ControlPath != "" && len(tunnel.HopAuths) > 0 {
			masters[tunnel.ControlPath] = tunnel
		}
	}

	// We have tunnels
	response.AddMessage("OK", "INFO")
	for alias, tunnel := range d.tunnels {
		status := DaemonStatus{
			Hostname:          alias,
			Pid:               tunnel.Pid,
			StartDate:         tunnel.StartDate.Format(time.RFC3339),
			LastConnectedTime: tunnel.LastConnectedTime.Format(time.RFC3339),
			RetryCount:        tunnel.RetryCount,
			TotalReconnects:   tunnel.TotalReconnects,
			AutoReconnect:     tunnel.AutoReconnect,
			State:             tunnel.State,
			Environment:       tunnel.Environment,
			ResolvedHost:      tunnel.ResolvedHost,
			JumpChain:         tunnel.JumpChain,
			HopAuths:          resolveReusedHops(tunnel.HopAuths, masters),
		}

		// Add disconnected time if tunnel is disconnected or reconnecting
		if (tunnel.State == StateDisconnected || tunnel.State == StateReconnecting) && !tunnel.DisconnectedTime.IsZero() {
			status.DisconnectedTime = tunnel.DisconnectedTime.Format(time.RFC3339)
		}

		// Add next retry time if tunnel is in reconnecting state
		if tunnel.State == StateReconnecting && !tunnel.NextRetryTime.IsZero() {
			status.NextRetry = tunnel.NextRetryTime.Format(time.RFC3339)
		}

		statuses = append(statuses, status)
	}
	response.AddData(statuses)

	return response
}

// resolveReusedHops returns a copy of hopAuths where hops that reused a
// ControlMaster socket owned by one of the given tunnels carry that tunnel's
// destination authentication. Hops whose master isn't ours are left as-is.
func resolveReusedHops(hopAuths []HopAuth, masters map[string]Tunnel) []HopAuth {
	if len(hopAuths) == 0 {
		return hopAuths
	}
	resolved := make([]HopAuth, len(hopAuths))
	copy(resolved, hopAuths)
	for i, hop := range resolved {
		if !hop.Reused || hop.ControlPath == "" {
			continue
		}
		master, ok := masters[hop.ControlPath]
		if !ok {
			continue
		}
		masterAuth := master.HopAuths[len(master.HopAuths)-1]
		resolved[i].Identity = masterAuth.Identity
		resolved[i].Method = masterAuth.Method
	}
	return resolved
}

func (d *Daemon) getVersion() Response {
	response := Response{}

	// Return the daemon version and mode information
	response.AddMessage("OK", "INFO")
	data := map[string]interface{}{
		"version":   core.Version,
		"is_remote": d.isRemote,
		"pid":       os.Getpid(),
	}

	// Add monitored PID if in remote mode
	if d.isRemote && d.parentMonitor != nil {
		data["monitored_pid"] = d.parentMonitor.monitoredPID
	}

	response.AddData(data)

	return response
}

// handleAskpass validates the token and returns the password
func (d *Daemon) handleAskpass(alias, token string) Response {
	d.mu.Lock()
	defer d.mu.Unlock()

	response := Response{}

	// Validate token matches the stored alias
	storedAlias, exists := d.askpassTokens[token]
	if !exists || storedAlias != alias {
		// Invalid token or alias mismatch
		response.AddMessage("", "ERROR")
		return response
	}

	// Token is valid, retrieve password from keyring
	password, err := keyring.GetPassword(alias)
	if err != nil || password == "" {
		response.AddMessage("", "ERROR")
		return response
	}

	// Return password in the message (it will be output to stdout by askpass command)
	response.AddMessage(password, "INFO")

	// Don't delete token yet - SSH might call askpass multiple times
	// Token will be cleaned up when tunnel stops

	return response
}

// handleCompanionInit validates the token and returns the command to execute
// This is like ASKPASS - validates token and returns useful data in one call
func (d *Daemon) handleCompanionInit(alias, name, token string) Response {
	d.mu.Lock()
	defer d.mu.Unlock()

	response := Response{}

	// Validate token matches the stored alias
	storedAlias, exists := d.askpassTokens[token]
	if !exists || storedAlias != alias {
		response.AddMessage("Invalid token", "ERROR")
		return response
	}

	// Look up the companion command from config
	tunnelConfig, exists := core.Config.Tunnels[alias]
	if !exists {
		response.AddMessage(fmt.Sprintf("Tunnel '%s' not found in config", alias), "ERROR")
		return response
	}

	var command string
	for _, comp := range tunnelConfig.Companions {
		if comp.Name == name {
			command = comp.Command
			break
		}
	}

	if command == "" {
		response.AddMessage(fmt.Sprintf("Companion '%s' not found in tunnel '%s'", name, alias), "ERROR")
		return response
	}

	// Return the command to execute
	response.AddMessage(command, "INFO")
	return response
}

// resetRetries resets retry counters for all tunnels to zero
func (d *Daemon) resetRetries() Response {
	d.mu.Lock()
	defer d.mu.Unlock()

	response := Response{}

	if len(d.tunnels) == 0 {
		response.AddMessage("No tunnels to reset.", "WARN")
		return response
	}

	resetCount := 0
	for alias, tunnel := range d.tunnels {
		// Reset tunnels that have any retry activity (current or historical)
		if tunnel.RetryCount > 0 || tunnel.TotalReconnects > 0 || tunnel.State == StateReconnecting {
			tunnel.RetryCount = 0
			tunnel.TotalReconnects = 0
			tunnel.NextRetryTime = time.Time{} // Clear next retry time
			// Note: We keep the tunnel in its current state (connected/disconnected/reconnecting)
			// but reset all retry/reconnect counters to give it a fresh start
			d.tunnels[alias] = tunnel
			resetCount++
			slog.Info(fmt.Sprintf("Reset retry counters for tunnel '%s'", alias))
		}
	}

	if resetCount == 0 {
		response.AddMessage("No tunnels needed resetting.", "INFO")
	} else if resetCount == 1 {
		response.AddMessage("Reset 1 tunnel's retry counters.", "INFO")
	} else {
		response.AddMessage(fmt.Sprintf("Reset %d tunnels' retry counters.", resetCount), "INFO")
	}

	return response
}

// This makes it safe to call multiple times from multiple goroutines.
func (d *Daemon) shutdown() {
	d.shutdownOnce.Do(func() {
		slog.Info("Executing shutdown sequence...")

		// Stop state orchestrator
		stopStateOrchestrator()

		// Stop all companion scripts
		slog.Debug("Stopping all companion scripts...")
		d.companionMgr.StopAllCompanions()

		// Cancel context to stop all background tasks
		if d.cancelFunc != nil {
			d.cancelFunc()
		}

		d.mu.Lock()
		defer d.mu.Unlock()

		// Disconnect and kill all tunnels first
		tunnelCount := len(d.tunnels)
		for alias, tunnel := range d.tunnels {
			// Log disconnect event before killing
			if d.database != nil {
				slog.Debug("Logging disconnect event for tunnel during shutdown", "alias", alias)
				if err := d.database.LogTunnelEvent(alias, "disconnect", "Daemon shutdown"); err != nil {
					slog.Error("Failed to log tunnel disconnect during shutdown", "error", err, "alias", alias)
				} else {
					slog.Debug("Successfully logged disconnect event", "alias", alias)
				}
			}

			// Gracefully terminate the tunnel process
			// Handle both normal tunnels (with Cmd) and adopted tunnels (PID only)
			const shutdownTimeout = 5 * time.Second
			if tunnel.Cmd != nil && tunnel.Cmd.Process != nil {
				// Normal tunnel spawned by this daemon
				pid := tunnel.Cmd.Process.Pid
				slog.Debug("Terminating tunnel process", "alias", alias, "pid", pid)
				if err := gracefulTerminate(tunnel.Cmd.Process, shutdownTimeout, alias); err != nil {
					slog.Error("Failed to terminate tunnel process", "error", err, "alias", alias, "pid", pid)
				}
			} else if tunnel.Pid > 0 {
				// Adopted tunnel from hot reload - terminate by PID
				pid := tunnel.Pid
				slog.Debug("Terminating adopted tunnel process", "alias", alias, "pid", pid)
				process, err := os.FindProcess(pid)
				if err != nil {
					slog.Error("Failed to find tunnel process", "error", err, "alias", alias, "pid", pid)
				} else {
					if err := gracefulTerminate(process, shutdownTimeout, alias); err != nil {
						slog.Error("Failed to terminate adopted tunnel process", "error", err, "alias", alias, "pid", pid)
					}
				}
			} else {
				slog.Warn("Tunnel has no process reference, cannot terminate", "alias", alias)
			}
		}

		// Log daemon stop event as the final event after all tunnels are disconnected
		if d.database != nil {
			version := core.FormatVersion(core.Version)
			details := fmt.Sprintf("daemon stopped - version: %s, PID: %d, remote: %v, active tunnels: %d", version, os.Getpid(), d.isRemote, tunnelCount)
			if err := d.database.LogDaemonEvent("stop", details); err != nil {
				slog.Error("Failed to log daemon stop event", "error", err)
			}
		}

		// Flush database to ensure all events are written before daemon exits
		if d.database != nil {
			if err := d.database.Flush(); err != nil {
				slog.Error("Failed to flush database during shutdown", "error", err)
			}
		}

		// Close database after all logging is complete
		if d.database != nil {
			if err := d.database.Close(); err != nil {
				slog.Error("Failed to close database during shutdown", "error", err)
			} else {
				slog.Info("Database closed successfully")
			}
		}

		d.tunnels = make(map[string]Tunnel)
	})
}

// checkOnlineStatus checks if we're currently online
func (d *Daemon) checkOnlineStatus() bool {
	if stateOrchestrator != nil {
		return stateOrchestrator.IsOnline()
	}
	return false
}

// hasEstablishedTCPConnection checks if a process has any ESTABLISHED TCP connections
// This is used to verify that SSH connections are actually alive, not just that the process exists
func hasEstablishedTCPConnection(pid int) bool {
	conns, err := psnet.ConnectionsPid("tcp", int32(pid))
	if err != nil {
		slog.Debug("Failed to get connections for PID", "pid", pid, "error", err)
		return false
	}

	slog.Debug("TCP connection check", "pid", pid, "total_connections", len(conns))

	for _, conn := range conns {
		slog.Debug("TCP connection detail",
			"pid", pid,
			"status", conn.Status,
			"local", fmt.Sprintf("%s:%d", conn.Laddr.IP, conn.Laddr.Port),
			"remote", fmt.Sprintf("%s:%d", conn.Raddr.IP, conn.Raddr.Port))
		if conn.Status == "ESTABLISHED" {
			return true
		}
	}

	if len(conns) == 0 {
		slog.Debug("No TCP connections found for PID (lsof may have returned empty)", "pid", pid)
	}

	return false
}

// checkTunnelHealth verifies that a tunnel's SSH connection is actually alive
// Returns true if the connection is healthy, false if it should be considered dead
func (d *Daemon) checkTunnelHealth(alias string, pid int) bool {
	// First check if the process exists
	process, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	if err := process.Signal(syscall.Signal(0)); err != nil {
		return false
	}

	// Process exists, now check if it has an established TCP connection
	return hasEstablishedTCPConnection(pid)
}

// checkAllTunnelHealth checks all tunnels and marks dead ones for reconnection
// This is called periodically and on network state changes
func (d *Daemon) checkAllTunnelHealth(reason string) {
	const (
		minConnectionAge      = 60 * time.Second // Skip health checks for recently connected tunnels
		requiredFailures      = 2                // Require consecutive failures before killing
	)

	d.mu.Lock()
	type tunnelCheck struct {
		pid               int
		lastConnectedTime time.Time
		failures          int
	}
	tunnelsToCheck := make(map[string]tunnelCheck) // alias -> check info
	for alias, tunnel := range d.tunnels {
		if tunnel.State == StateConnected {
			tunnelsToCheck[alias] = tunnelCheck{
				pid:               tunnel.Pid,
				lastConnectedTime: tunnel.LastConnectedTime,
				failures:          tunnel.HealthCheckFailures,
			}
		}
	}
	d.mu.Unlock()

	if len(tunnelsToCheck) == 0 {
		return
	}

	slog.Debug("Checking tunnel health", "reason", reason, "tunnel_count", len(tunnelsToCheck))

	for alias, check := range tunnelsToCheck {
		// Skip health checks for recently connected tunnels
		connectionAge := time.Since(check.lastConnectedTime)
		if connectionAge < minConnectionAge {
			slog.Debug("Skipping health check for recently connected tunnel",
				"alias", alias,
				"age", connectionAge.Round(time.Second),
				"min_age", minConnectionAge)
			continue
		}

		if !d.checkTunnelHealth(alias, check.pid) {
			// Increment failure count
			d.mu.Lock()
			tunnel, exists := d.tunnels[alias]
			if !exists || tunnel.Pid != check.pid {
				d.mu.Unlock()
				continue // Tunnel was removed or replaced
			}
			tunnel.HealthCheckFailures++
			failures := tunnel.HealthCheckFailures
			d.tunnels[alias] = tunnel
			d.mu.Unlock()

			slog.Warn("Tunnel health check failed",
				"alias", alias,
				"pid", check.pid,
				"consecutive_failures", failures,
				"required_failures", requiredFailures,
				"reason", reason)

			if failures < requiredFailures {
				slog.Info("Not killing tunnel yet, waiting for more consecutive failures",
					"alias", alias,
					"failures", failures,
					"required", requiredFailures)
				continue
			}

			slog.Warn("Tunnel connection is dead, killing process to trigger reconnection",
				"alias", alias,
				"pid", check.pid,
				"consecutive_failures", failures,
				"reason", reason)

			// Log to database
			if d.database != nil {
				details := fmt.Sprintf("Health check failed (%s), %d consecutive failures, killing PID %d", reason, failures, check.pid)
				if err := d.database.LogTunnelEvent(alias, "health_check_failed", details); err != nil {
					slog.Error("Failed to log health check failure", "error", err)
				}
			}

			// Kill the SSH process - the monitor goroutine will handle reconnection
			process, err := os.FindProcess(check.pid)
			if err == nil {
				process.Kill()
			}
		} else {
			// Health check passed - reset failure count if it was non-zero
			d.mu.Lock()
			tunnel, exists := d.tunnels[alias]
			if exists && tunnel.Pid == check.pid && tunnel.HealthCheckFailures > 0 {
				slog.Debug("Tunnel health check passed, resetting failure count",
					"alias", alias,
					"previous_failures", tunnel.HealthCheckFailures)
				tunnel.HealthCheckFailures = 0
				d.tunnels[alias] = tunnel
			}
			d.mu.Unlock()
		}
	}
}

// startHealthCheckLoop starts a goroutine that periodically checks tunnel health
func (d *Daemon) startHealthCheckLoop() {
	go func() {
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()

		for {
			select {
			case <-d.ctx.Done():
				return
			case <-ticker.C:
				d.checkAllTunnelHealth("periodic_check")
			}
		}
	}()
	slog.Info("Started tunnel health check loop", "interval", "30s")
}

// handleOnlineChange is called when the online sensor changes state
// This triggers health checks when coming back online to detect dead SSH connections
func (d *Daemon) handleOnlineChange(wasOnline, isOnline bool) {
	slog.Info("Online status changed", "was_online", wasOnline, "is_online", isOnline)

	// When coming back online, check all tunnel health immediately
	// This catches SSH connections that died during the offline period
	if isOnline && !wasOnline {
		slog.Info("Back online, checking tunnel health")
		// Small delay to let network stabilize
		time.Sleep(2 * time.Second)
		d.checkAllTunnelHealth("back_online")
	}
}

// ContextStatus represents the current security context information
type ContextStatus struct {
	Context       string              `json:"context"`
	Location      string              `json:"location,omitempty"`
	LastChange    string              `json:"last_change"`
	Uptime        string              `json:"uptime"`
	Sensors       map[string]string   `json:"sensors"`
	ChangeHistory []ContextChangeInfo `json:"change_history,omitempty"`
	SensorChanges []SensorChangeInfo  `json:"sensor_changes,omitempty"`
	TunnelEvents  []TunnelEventInfo   `json:"tunnel_events,omitempty"`
	DaemonEvents  []DaemonEventInfo   `json:"daemon_events,omitempty"`
}

// ContextChangeInfo represents a context change event
type ContextChangeInfo struct {
	From         string `json:"from"`
	To           string `json:"to"`
	FromLocation string `json:"from_location,omitempty"`
	ToLocation   string `json:"to_location,omitempty"`
	Timestamp    string `json:"timestamp"`
	Trigger      string `json:"trigger"`
}

// SensorChangeInfo represents a sensor state change
type SensorChangeInfo struct {
	SensorName string `json:"sensor_name"`
	SensorType string `json:"sensor_type"`
	OldValue   string `json:"old_value"`
	NewValue   string `json:"new_value"`
	Timestamp  string `json:"timestamp"`
}

// TunnelEventInfo represents a tunnel lifecycle event
type TunnelEventInfo struct {
	TunnelAlias string `json:"tunnel_alias"`
	EventType   string `json:"event_type"`
	Details     string `json:"details,omitempty"`
	Timestamp   string `json:"timestamp"`
}

// DaemonEventInfo represents a daemon lifecycle event
type DaemonEventInfo struct {
	EventType string `json:"event_type"`
	Details   string `json:"details,omitempty"`
	Timestamp string `json:"timestamp"`
}

// getContextStatus returns the current security context status
func (d *Daemon) getContextStatus(eventLimit int) Response {
	response := Response{}

	// Check if state orchestrator is initialized
	if stateOrchestrator == nil {
		response.AddMessage("State orchestrator not initialized", "ERROR")
		return response
	}

	// Get current state
	currentState := stateOrchestrator.GetCurrentState()

	// Build sensor map from state
	sensors := make(map[string]string)
	sensors["process_tag"] = core.ProcessTag()
	sensors["online"] = fmt.Sprintf("%v", currentState.Online)
	sensors["context"] = currentState.Context
	sensors["location"] = currentState.Location
	if currentState.PublicIPv4 != nil {
		sensors["public_ipv4"] = currentState.PublicIPv4.String()
	}
	// The per-source addresses only say something when they differ: the
	// network routes TCP and UDP through different egress addresses, or one
	// source is dark. When they agree they would just repeat public_ipv4.
	if currentState.PublicIPv4TCP != nil && currentState.PublicIPv4DNS != nil &&
		!currentState.PublicIPv4TCP.Equal(currentState.PublicIPv4DNS) {
		sensors["public_ipv4_tcp"] = currentState.PublicIPv4TCP.String()
		sensors["public_ipv4_dns"] = currentState.PublicIPv4DNS.String()
	}
	if currentState.PublicIPv6 != nil {
		sensors["public_ipv6"] = currentState.PublicIPv6.String()
	}
	if currentState.LocalIPv4 != nil {
		sensors["local_ipv4"] = currentState.LocalIPv4.String()
	}

	// Change history is no longer maintained in-memory
	// It can be retrieved from the database if needed
	var changeHistory []ContextChangeInfo

	// Get recent sensor changes, tunnel events, and daemon events from database
	// Fetch eventLimit of each type, then combine and limit to eventLimit total
	var sensorChanges []SensorChangeInfo
	var tunnelEvents []TunnelEventInfo
	var daemonEvents []DaemonEventInfo

	if d.database != nil {
		// Fetch sensor changes
		dbSensorChanges, err := d.database.GetRecentSensorChanges(eventLimit)
		if err != nil {
			slog.Warn("Failed to fetch sensor changes from database", "error", err)
		} else {
			sensorChanges = make([]SensorChangeInfo, 0, len(dbSensorChanges))
			for _, sc := range dbSensorChanges {
				sensorChanges = append(sensorChanges, SensorChangeInfo{
					SensorName: sc.SensorName,
					SensorType: sc.SensorType,
					OldValue:   sc.OldValue,
					NewValue:   sc.NewValue,
					Timestamp:  sc.Timestamp.Format(time.RFC3339Nano),
				})
			}
		}

		// Fetch tunnel events
		dbTunnelEvents, err := d.database.GetRecentTunnelEvents(eventLimit)
		if err != nil {
			slog.Warn("Failed to fetch tunnel events from database", "error", err)
		} else {
			tunnelEvents = make([]TunnelEventInfo, 0, len(dbTunnelEvents))
			for _, te := range dbTunnelEvents {
				tunnelEvents = append(tunnelEvents, TunnelEventInfo{
					TunnelAlias: te.TunnelAlias,
					EventType:   te.EventType,
					Details:     te.Details,
					Timestamp:   te.Timestamp.Format(time.RFC3339Nano),
				})
			}
		}

		// Fetch daemon events
		dbDaemonEvents, err := d.database.GetRecentDaemonEvents(eventLimit)
		if err != nil {
			slog.Warn("Failed to fetch daemon events from database", "error", err)
		} else {
			daemonEvents = make([]DaemonEventInfo, 0, len(dbDaemonEvents))
			for _, de := range dbDaemonEvents {
				daemonEvents = append(daemonEvents, DaemonEventInfo{
					EventType: de.EventType,
					Details:   de.Details,
					Timestamp: de.Timestamp.Format(time.RFC3339Nano),
				})
			}
		}

		// Combine events and sort by timestamp to get the most recent eventLimit events
		type combinedEvent struct {
			timestamp  time.Time
			sensorInfo *SensorChangeInfo
			tunnelInfo *TunnelEventInfo
			daemonInfo *DaemonEventInfo
		}
		combined := make([]combinedEvent, 0, len(sensorChanges)+len(tunnelEvents)+len(daemonEvents))

		for i := range sensorChanges {
			ts, err := time.Parse(time.RFC3339Nano, sensorChanges[i].Timestamp)
			if err != nil {
				continue
			}
			combined = append(combined, combinedEvent{
				timestamp:  ts,
				sensorInfo: &sensorChanges[i],
			})
		}

		for i := range tunnelEvents {
			ts, err := time.Parse(time.RFC3339Nano, tunnelEvents[i].Timestamp)
			if err != nil {
				continue
			}
			combined = append(combined, combinedEvent{
				timestamp:  ts,
				tunnelInfo: &tunnelEvents[i],
			})
		}

		for i := range daemonEvents {
			ts, err := time.Parse(time.RFC3339Nano, daemonEvents[i].Timestamp)
			if err != nil {
				continue
			}
			combined = append(combined, combinedEvent{
				timestamp:  ts,
				daemonInfo: &daemonEvents[i],
			})
		}

		// Sort by timestamp (most recent first)
		sort.Slice(combined, func(i, j int) bool {
			return combined[i].timestamp.After(combined[j].timestamp)
		})

		// Limit to eventLimit total events
		if len(combined) > eventLimit {
			combined = combined[:eventLimit]
		}

		// Split back into separate slices
		sensorChanges = make([]SensorChangeInfo, 0, eventLimit)
		tunnelEvents = make([]TunnelEventInfo, 0, eventLimit)
		daemonEvents = make([]DaemonEventInfo, 0, eventLimit)
		for _, e := range combined {
			if e.sensorInfo != nil {
				sensorChanges = append(sensorChanges, *e.sensorInfo)
			}
			if e.tunnelInfo != nil {
				tunnelEvents = append(tunnelEvents, *e.tunnelInfo)
			}
			if e.daemonInfo != nil {
				daemonEvents = append(daemonEvents, *e.daemonInfo)
			}
		}
	}

	// Build status - prefer display names, fallback to internal names
	contextName := currentState.ContextDisplayName
	if contextName == "" {
		contextName = currentState.Context
	}
	locationName := currentState.LocationDisplayName
	if locationName == "" {
		locationName = currentState.Location
	}

	status := ContextStatus{
		Context:       contextName,
		Location:      locationName,
		LastChange:    currentState.Timestamp.Format(time.RFC3339),
		Uptime:        time.Since(currentState.Timestamp).Round(time.Second).String(),
		Sensors:       sensors,
		ChangeHistory: changeHistory,
		SensorChanges: sensorChanges,
		TunnelEvents:  tunnelEvents,
		DaemonEvents:  daemonEvents,
	}

	response.AddMessage("OK", "INFO")
	response.AddData(status)
	return response
}

// stopDaemon handles the STOP command to shutdown the daemon
func (d *Daemon) stopDaemon() Response {
	response := Response{}

	d.mu.Lock()
	tunnelCount := len(d.tunnels)
	d.mu.Unlock()

	if tunnelCount > 0 {
		response.AddMessage(fmt.Sprintf("Stopping daemon and disconnecting %d active tunnel(s)...", tunnelCount), "INFO")
	} else {
		response.AddMessage("Stopping daemon...", "INFO")
	}

	return response
}

// reloadConfig reloads the configuration and restarts the state orchestrator
func (d *Daemon) reloadConfig() error {
	// Save the old config in case we need to roll back
	oldConfig := core.Config

	// Reload the configuration (main file + config.d/ fragments)
	configPath := filepath.Join(core.Config.ConfigPath, "config.hcl")
	configDPath := filepath.Join(core.Config.ConfigPath, "config.d")
	newConfig, err := core.LoadConfigDir(configPath, configDPath)
	if err != nil {
		// Config parsing failed - keep the old config and log error
		errMsg := err.Error()
		errMsg = strings.TrimPrefix(errMsg, "failed to parse HCL config: ")

		if idx := strings.Index(errMsg, ":\n"); idx != -1 {
			errMsg = errMsg[:idx]
		}

		slog.Error("Configuration has errors, keeping previous configuration",
			"error", errMsg)
		return fmt.Errorf("config parse error")
	}

	// Preserve the config path
	newConfig.ConfigPath = oldConfig.ConfigPath

	// Update the global config
	core.Config = newConfig

	// Reload the state orchestrator with new config
	if err := d.reloadStateOrchestrator(); err != nil {
		// Rollback to old config
		core.Config = oldConfig
		slog.Error("Failed to reload state orchestrator", "error", err)
		return fmt.Errorf("state orchestrator reload failed")
	}

	slog.Info("Configuration reloaded successfully")
	return nil
}

// watchConfig sets up automatic config file watching
func (d *Daemon) watchConfig() {
	// Watch the config file manually using fsnotify
	configPath := filepath.Join(core.Config.ConfigPath, "config.hcl")
	configDPath := filepath.Join(core.Config.ConfigPath, "config.d")

	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		slog.Error("Failed to create config file watcher", "error", err)
		return
	}

	if err := watcher.Add(configPath); err != nil {
		slog.Error("Failed to watch config file", "error", err, "path", configPath)
		watcher.Close()
		return
	}

	// Also watch config.d/ directory if it exists (catches file creation/modification/deletion within it)
	if info, err := os.Stat(configDPath); err == nil && info.IsDir() {
		if err := watcher.Add(configDPath); err != nil {
			slog.Warn("Failed to watch config.d directory", "error", err, "path", configDPath)
		} else {
			slog.Info("Watching config.d directory for changes", "path", configDPath)
		}
	}

	// Set up a debounced reload handler
	var reloadTimer *time.Timer
	var reloadMutex sync.Mutex

	go func() {
		defer watcher.Close()

		for {
			select {
			case <-d.ctx.Done():
				return
			case event, ok := <-watcher.Events:
				if !ok {
					return
				}

				// Log ALL events for debugging (helps identify editor-specific behaviors)
				slog.Debug("Filesystem event on config file", "event", event.Op.String(), "file", event.Name)

				// Re-add watch after RENAME, REMOVE, or CREATE events
				// Editors using atomic writes remove the original from the watch list.
				// We may need to retry if the file doesn't exist yet during the atomic operation.
				if event.Op&(fsnotify.Rename|fsnotify.Remove|fsnotify.Create) != 0 {
					go func() {
						// Retry with exponential backoff (10ms, 20ms, 40ms, 80ms, 160ms)
						for attempt := 0; attempt < 5; attempt++ {
							if attempt > 0 {
								delay := time.Duration(10<<uint(attempt-1)) * time.Millisecond
								time.Sleep(delay)
							}

							// Remove old watch (ignore errors - it might not exist)
							watcher.Remove(configPath)

							// Try to add the watch
							if err := watcher.Add(configPath); err == nil {
								slog.Debug("Successfully re-added watch", "path", configPath, "attempt", attempt+1)
								return
							} else if attempt == 4 {
								// Only log error on final attempt
								slog.Error("Failed to re-add watch after multiple attempts", "error", err, "path", configPath)
							}
						}
					}()
				}

				// Reload on write, create, or rename events
				// Many editors use atomic rename operations instead of direct writes
				if event.Op&(fsnotify.Write|fsnotify.Create|fsnotify.Rename) == 0 {
					slog.Debug("Ignoring event (not write/create/rename)", "event", event.Op.String())
					continue
				}

				slog.Debug("Config file change detected, will reload", "event", event.Op.String(), "file", event.Name)

				reloadMutex.Lock()
				// Debounce: wait 500ms after last change before reloading
				if reloadTimer != nil {
					reloadTimer.Stop()
				}

				reloadTimer = time.AfterFunc(500*time.Millisecond, func() {
					slog.Info("Configuration file changed, reloading...", "file", event.Name)
					if err := d.reloadConfig(); err != nil {
						// Error already logged in reloadConfig() with details
						// Just log that reload failed (no need to repeat the error)
						slog.Debug("Config reload failed", "error", err)
					} else {
						slog.Info("Configuration reloaded successfully")
					}
				})
				reloadMutex.Unlock()

			case err, ok := <-watcher.Errors:
				if !ok {
					return
				}
				slog.Error("Config file watcher error", "error", err)
			}
		}
	}()

	slog.Info("Watching configuration file for changes")
}

// findOverseerSSHProcesses finds SSH processes started by overseer daemon
// by looking for processes with "overseer-daemon" in their command line
func findOverseerSSHProcesses() ([]int, error) {
	// Use pgrep to find SSH processes with our marker
	// -f: match against full command line
	// The marker "overseer-daemon" is added via SSH's -o option
	cmd := exec.Command("pgrep", "-f", "overseer-daemon="+core.ProcessTag())
	output, err := cmd.Output()
	if err != nil {
		// pgrep returns exit code 1 when no processes found - that's OK
		if exitErr, ok := err.(*exec.ExitError); ok {
			if exitErr.ExitCode() == 1 {
				return nil, nil // No matching processes
			}
		}
		return nil, fmt.Errorf("pgrep failed: %w", err)
	}

	// Parse PIDs from output (one per line)
	lines := strings.Split(strings.TrimSpace(string(output)), "\n")
	pids := make([]int, 0, len(lines))
	myPID := os.Getpid()
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		pid, err := strconv.Atoi(line)
		if err != nil {
			slog.Warn("Failed to parse PID from pgrep output", "line", line, "error", err)
			continue
		}
		// Skip our own PID — pgrep matches the daemon itself
		// since its cmdline contains "--overseer-daemon=<tag>"
		if pid == myPID {
			continue
		}
		pids = append(pids, pid)
	}

	return pids, nil
}

// adoptExistingTunnels attempts to adopt tunnel processes from a previous daemon instance
// This enables hot reload - daemon can restart without killing active SSH tunnels
// Returns the number of successfully adopted tunnels
func (d *Daemon) adoptExistingTunnels() int {
	// Load tunnel state from previous daemon
	state, err := LoadTunnelState()
	if err != nil {
		slog.Warn("Failed to load tunnel state", "error", err)
		return 0
	}

	if state == nil {
		slog.Debug("No tunnel state file found (first run or clean restart)")
		return 0
	}

	slog.Info("Found tunnel state from previous daemon",
		"tunnel_count", len(state.Tunnels),
		"state_timestamp", state.Timestamp)

	adoptedCount := 0

	for _, info := range state.Tunnels {
		if d.adoptTunnel(info) {
			adoptedCount++
		}
	}

	if adoptedCount > 0 {
		slog.Info("Successfully adopted tunnels",
			"adopted", adoptedCount,
			"total", len(state.Tunnels))
	} else if len(state.Tunnels) > 0 {
		slog.Warn("Failed to adopt any tunnels, will reconnect via security rules")
	}

	// Clean up state file after processing
	if err := RemoveTunnelStateFile(); err != nil {
		slog.Warn("Failed to remove tunnel state file", "error", err)
	}

	return adoptedCount
}

// adoptTunnel attempts to adopt a single tunnel process
// Returns true if adoption succeeded, false otherwise
func (d *Daemon) adoptTunnel(info TunnelInfo) bool {
	// Validate that the process still exists and is the expected SSH tunnel
	if !ValidateTunnelProcess(info) {
		slog.Warn("Tunnel process validation failed, will not adopt",
			"alias", info.Alias,
			"pid", info.PID)
		return false
	}

	// Enrich-on-missing: a state file written by an older overseer (or by
	// an orphan-adoption that ran before enrichOrphanInfo existed) can
	// carry empty JumpChain + empty ResolvedHost. Re-derive from live
	// config now so status renders the adopted tunnel the same as a
	// freshly-connected one. Tunnels whose state file already has these
	// fields skip enrichment entirely, preserving whatever the original
	// connect-time logic recorded.
	if len(info.JumpChain) == 0 && info.ResolvedHost == "" {
		d.enrichOrphanInfo(&info)
	}

	d.mu.Lock()
	defer d.mu.Unlock()

	// Check if we already have a tunnel with this alias
	if _, exists := d.tunnels[info.Alias]; exists {
		slog.Warn("Tunnel alias already exists, skipping adoption",
			"alias", info.Alias,
			"existing_pid", d.tunnels[info.Alias].Pid,
			"adopt_pid", info.PID)
		return false
	}

	// Create tunnel entry
	// Note: Cmd will be nil for adopted tunnels - we can't recreate exec.Cmd
	// We'll monitor via PID polling instead
	// AskpassToken is empty for adopted tunnels - they're already authenticated and running
	tunnel := Tunnel{
		Hostname:          info.Hostname,
		Pid:               info.PID,
		Cmd:               nil, // Can't recreate exec.Cmd from PID
		StartDate:         info.StartDate,
		LastConnectedTime: info.LastConnectedTime,
		AskpassToken:      "", // Adopted tunnels don't need auth - already running
		RetryCount:        info.RetryCount,
		TotalReconnects:   info.TotalReconnects,
		AutoReconnect:     info.AutoReconnect,
		State:             TunnelState(info.State),
		Environment:       info.Environment,
		ResolvedHost:      info.ResolvedHost,
		JumpChain:         info.JumpChain,
		HopAuths:          info.HopAuths,
		ControlPath:       info.ControlPath,
	}

	d.tunnels[info.Alias] = tunnel

	// Start monitoring goroutine for adopted tunnel
	// Since we don't have exec.Cmd, we poll the process instead
	go d.monitorAdoptedTunnel(info.Alias, info.PID)

	slog.Info("Tunnel adopted successfully",
		"alias", info.Alias,
		"pid", info.PID,
		"age", time.Since(info.StartDate).Round(time.Second))

	// Log to database
	if d.database != nil {
		if err := d.database.LogTunnelEvent(info.Alias, "tunnel_adopted", fmt.Sprintf("PID: %d, age: %s", info.PID, time.Since(info.StartDate).Round(time.Second))); err != nil {
			slog.Error("Failed to log tunnel adoption event", "error", err)
		}
	}

	return true
}

// monitorAdoptedTunnel monitors an adopted tunnel process by polling its PID
// This is used instead of cmd.Wait() for tunnels we adopted from a previous daemon
func (d *Daemon) monitorAdoptedTunnel(alias string, pid int) {
	slog.Debug("Starting monitor for adopted tunnel", "alias", alias, "pid", pid)

	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-d.ctx.Done():
			// Daemon is shutting down
			return

		case <-ticker.C:
			// Check if process still exists and has an established TCP connection
			process, err := os.FindProcess(pid)
			processExists := err == nil && process.Signal(syscall.Signal(0)) == nil
			hasConnection := processExists && hasEstablishedTCPConnection(pid)

			if !processExists || !hasConnection {
				// Process died or connection is dead
				reason := "process died"
				if processExists && !hasConnection {
					reason = "TCP connection dead"
					// Kill the process since it's a zombie SSH
					process.Kill()
				}
				slog.Info("Adopted tunnel connection lost", "alias", alias, "pid", pid, "reason", reason)

				d.mu.Lock()
				tunnel, exists := d.tunnels[alias]
				if !exists {
					d.mu.Unlock()
					return
				}

				// Check if this is still the same tunnel we were monitoring
				// (tunnel may have been replaced by a rapid disconnect/connect cycle)
				if tunnel.Pid != pid {
					d.mu.Unlock()
					return // Tunnel was replaced, different monitor is watching it
				}

				// Log disconnect event
				if d.database != nil {
					d.database.LogTunnelEvent(alias, "disconnect", "Adopted tunnel process died")
				}

				// Mark as disconnected
				tunnel.State = StateDisconnected
				tunnel.DisconnectedTime = time.Now()
				d.tunnels[alias] = tunnel

				// Get max retries from config
				maxRetries := core.Config.SSH.MaxRetries

				// Reconnect with backoff until it succeeds or the retries run
				// out, the same as monitorTunnel does for a tunnel this daemon
				// started itself. A failed startTunnel leaves nothing behind to
				// retry, so this loop is the only thing that keeps trying.
				// d.mu is held at the top of every pass.
				for {
					// Check if auto-reconnect is enabled and we haven't exceeded max retries
					if !tunnel.AutoReconnect || tunnel.RetryCount >= maxRetries {
						// Clean up and don't reconnect
						delete(d.tunnels, alias)

						if tunnel.RetryCount >= maxRetries {
							slog.Info("Adopted tunnel exceeded max retry attempts, giving up",
								"alias", alias,
								"max_retries", maxRetries)

							if d.database != nil {
								details := fmt.Sprintf("Max retries (%d) exceeded", maxRetries)
								d.database.LogTunnelEvent(alias, "max_retries_exceeded", details)
							}
						} else {
							slog.Info("Adopted tunnel auto-reconnect disabled, not reconnecting", "alias", alias)
						}

						d.mu.Unlock()
						return
					}

					// Check if we're online before attempting reconnection.
					// While offline the tunnel stays listed as disconnected
					// and this monitor waits until the machine is back online.
					isOnline := d.checkOnlineStatus()
					if !isOnline {
						slog.Info("Adopted tunnel not reconnecting - currently offline (will retry when back online)",
							"alias", alias)
						d.mu.Unlock()
						if !d.waitUntilOnline(alias, func(t Tunnel) bool { return t.Pid == pid }) {
							return
						}
						d.mu.Lock()
						tunnel, exists = d.tunnels[alias]
						if !exists || tunnel.Pid != pid {
							d.mu.Unlock()
							return
						}
					}

					// Calculate backoff delay
					backoff := calculateBackoff(tunnel.RetryCount)
					tunnel.RetryCount++
					tunnel.LastRetryTime = time.Now()
					tunnel.State = StateReconnecting
					tunnel.NextRetryTime = time.Now().Add(backoff)

					slog.Info("Adopted tunnel will reconnect after backoff",
						"alias", alias,
						"backoff", backoff,
						"attempt", tunnel.RetryCount,
						"max_retries", maxRetries)

					// Update tunnel state
					d.tunnels[alias] = tunnel
					d.mu.Unlock()

					// Wait for backoff period
					time.Sleep(backoff)

					// Attempt to reconnect
					slog.Info("Attempting to reconnect adopted tunnel",
						"alias", alias,
						"attempt", tunnel.RetryCount,
						"max_retries", maxRetries)

					d.mu.Lock()
					// Check if tunnel still exists (might have been manually stopped during backoff)
					tunnel, exists = d.tunnels[alias]
					if !exists {
						d.mu.Unlock()
						return
					}

					// Check if tunnel was replaced during backoff (e.g., by a context change)
					if tunnel.Pid != pid {
						slog.Info("Adopted tunnel was replaced during reconnect backoff, aborting",
							"alias", alias,
							"original_pid", pid,
							"current_pid", tunnel.Pid)
						d.mu.Unlock()
						return
					}

					// Check if we're still online, and if not hold this attempt
					// until the machine is back online
					if !d.checkOnlineStatus() {
						slog.Info("Adopted tunnel reconnection on hold - went offline during backoff (will retry when back online)",
							"alias", alias)
						d.mu.Unlock()
						if !d.waitUntilOnline(alias, func(t Tunnel) bool { return t.Pid == pid }) {
							return
						}
						d.mu.Lock()
						tunnel, exists = d.tunnels[alias]
						if !exists || tunnel.Pid != pid {
							d.mu.Unlock()
							return
						}
					}

					// Remove tunnel from map before calling startTunnel()
					// startTunnel() will create a fresh entry with proper monitoring
					// Preserve environment from the existing tunnel
					env := tunnel.Environment
					delete(d.tunnels, alias)
					d.mu.Unlock()

					// Start the tunnel (this creates a new SSH process)
					response := d.startTunnel(alias, env)

					// Check if reconnection succeeded
					hasError := false
					for _, msg := range response.Messages {
						if msg.Status == "ERROR" {
							slog.Error("Adopted tunnel reconnection failed",
								"alias", alias,
								"error", msg.Message)
							hasError = true
						}
					}

					if !hasError {
						// Successfully reconnected - exit this monitor since the new tunnel
						// will have its own monitoring goroutine
						slog.Info("Adopted tunnel successfully reconnected",
							"alias", alias)
						return
					}

					// startTunnel removed the entry it failed to connect. Put ours
					// back, still carrying the retry count, so the tunnel stays
					// visible as reconnecting and the next pass can back off and
					// try again. If something else (a manual connect, a context
					// change) has taken the alias meanwhile, its own monitor owns
					// the tunnel now.
					d.mu.Lock()
					if _, exists := d.tunnels[alias]; exists {
						slog.Info("Adopted tunnel was replaced during reconnect, aborting",
							"alias", alias)
						d.mu.Unlock()
						return
					}
					tunnel.State = StateDisconnected
					d.tunnels[alias] = tunnel
				}
			}
		}
	}
}

// executeTunnelHooks executes tunnel lifecycle hooks (before_connect, after_connect)
// Hooks are fire-and-forget and do NOT block the tunnel connection
func (d *Daemon) executeTunnelHooks(alias, hookType string, hooks []core.HookConfig, tunnelState TunnelState) {
	if len(hooks) == 0 {
		return
	}

	slog.Info("Executing tunnel hooks", "alias", alias, "type", hookType, "count", len(hooks))

	for _, hook := range hooks {
		go d.executeSingleTunnelHook(alias, hookType, hook, tunnelState)
	}
}

// executeSingleTunnelHook executes a single tunnel hook with timeout
func (d *Daemon) executeSingleTunnelHook(alias, hookType string, hook core.HookConfig, tunnelState TunnelState) {
	startTime := time.Now()

	// Apply timeout
	timeout := hook.Timeout
	if timeout == 0 {
		timeout = 30 * time.Second
	}
	ctx, cancel := context.WithTimeout(d.ctx, timeout)
	defer cancel()

	// Build environment
	env := os.Environ()
	hookEnv := map[string]string{
		"OVERSEER_HOOK_TYPE":        hookType,
		"OVERSEER_HOOK_TARGET_TYPE": "tunnel",
		"OVERSEER_HOOK_TARGET":      alias,
		"OVERSEER_TUNNEL_ALIAS":     alias,
		"OVERSEER_TUNNEL_STATE":     string(tunnelState),
	}
	for k, v := range hookEnv {
		env = append(env, fmt.Sprintf("%s=%s", k, v))
	}

	// Create command via shell
	cmd := exec.CommandContext(ctx, "sh", "-c", hook.Command)
	cmd.Env = env

	// Set up process group for clean termination
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setpgid: true,
	}

	// Run the command
	err := cmd.Run()
	duration := time.Since(startTime)

	// Determine success and log
	success := err == nil
	var eventType, details string

	if success {
		eventType = "hook_executed"
		details = fmt.Sprintf("%s hook - duration: %s", hookType, duration)
		slog.Info("Tunnel hook executed",
			"alias", alias,
			"type", hookType,
			"command", hook.Command,
			"duration", duration)
	} else {
		if ctx.Err() == context.DeadlineExceeded {
			eventType = "hook_timeout"
			details = fmt.Sprintf("%s hook - timeout after %s", hookType, timeout)
			slog.Warn("Tunnel hook timed out",
				"alias", alias,
				"type", hookType,
				"command", hook.Command,
				"timeout", timeout)
			// Kill the process group
			if cmd.Process != nil {
				syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			}
		} else {
			eventType = "hook_failed"
			details = fmt.Sprintf("%s hook - %v", hookType, err)
			slog.Warn("Tunnel hook failed",
				"alias", alias,
				"type", hookType,
				"command", hook.Command,
				"error", err)
		}
	}

	// Log to database
	if d.database != nil {
		identifier := fmt.Sprintf("%s:tunnel:%s", hookType, alias)
		if err := d.database.LogTunnelEvent(identifier, eventType, details); err != nil {
			slog.Warn("Failed to log tunnel hook event", "error", err)
		}
	}
}
