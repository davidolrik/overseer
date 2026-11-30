package daemon

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.olrik.dev/overseer/internal/core"
	"go.olrik.dev/overseer/internal/service"
)

var (
	versionCheckOnce sync.Once
	versionWarned    bool
)

// SendCommand connects to the daemon, sends a command, and returns the response.
func SendCommand(command string) (Response, error) {
	response := Response{}

	conn, err := net.Dial("unix", core.GetSocketPath())
	if err != nil {
		return response, err
	}
	defer conn.Close()

	if _, err := conn.Write([]byte(command + "\n")); err != nil {
		return response, fmt.Errorf("failed to send command to daemon: %w", err)
	}
	bytes, err := io.ReadAll(conn)
	if err != nil {
		return response, fmt.Errorf("failed to read response from daemon: %w", err)
	}

	if err := json.Unmarshal(bytes, &response); err != nil {
		return response, fmt.Errorf("failed to parse response from daemon: %w", err)
	}

	return response, nil
}

// sendCommandWithTimeout connects to the daemon with a timeout, preventing the polling loop
// from blocking indefinitely if the socket exists but Accept hasn't been called yet.
func sendCommandWithTimeout(command string, timeout time.Duration) (Response, error) {
	response := Response{}

	conn, err := net.DialTimeout("unix", core.GetSocketPath(), timeout)
	if err != nil {
		return response, err
	}
	defer conn.Close()

	deadline := time.Now().Add(timeout)
	conn.SetDeadline(deadline)

	if _, err := conn.Write([]byte(command + "\n")); err != nil {
		return response, fmt.Errorf("failed to send command to daemon: %w", err)
	}
	bytes, err := io.ReadAll(conn)
	if err != nil {
		return response, fmt.Errorf("failed to read response from daemon: %w", err)
	}

	if err := json.Unmarshal(bytes, &response); err != nil {
		return response, fmt.Errorf("failed to parse response from daemon: %w", err)
	}

	return response, nil
}

// SendCommandStreaming connects to the daemon, sends a command, and streams response messages.
// Each message is logged as it arrives, allowing real-time progress feedback.
// Returns an error if the connection or command fails.
func SendCommandStreaming(command string) error {
	conn, err := net.Dial("unix", core.GetSocketPath())
	if err != nil {
		return err
	}
	defer conn.Close()

	if _, err := conn.Write([]byte(command + "\n")); err != nil {
		return fmt.Errorf("failed to send command to daemon: %w", err)
	}

	// Read response line by line - each line is a JSON message
	reader := bufio.NewReader(conn)
	for {
		line, err := reader.ReadBytes('\n')
		if err != nil {
			if err == io.EOF {
				return nil // Normal end of stream
			}
			return fmt.Errorf("failed to read response from daemon: %w", err)
		}

		// Skip empty lines
		if len(line) <= 1 {
			continue
		}

		// Parse and log the message
		var msg ResponseMessage
		if err := json.Unmarshal(line, &msg); err != nil {
			// If it's not a valid ResponseMessage, might be the final empty response
			continue
		}

		// Log the message based on status
		switch msg.Status {
		case "DEBUG":
			slog.Debug(msg.Message)
		case "INFO":
			slog.Info(msg.Message)
		case "WARN":
			slog.Warn(msg.Message)
		case "ERROR":
			slog.Error(msg.Message)
		default:
			slog.Info(msg.Message)
		}
	}
}

// EnsureDaemonIsRunning handles the auto-start logic.
func EnsureDaemonIsRunning() {
	if _, err := SendCommand("STATUS"); err == nil {
		return // Daemon is running
	}

	slog.Info("Daemon not running. Starting it now...")
	if err := LaunchDaemon(true); err != nil {
		slog.Error(fmt.Sprintf("Fatal: %v", err))
		os.Exit(1)
	}
	slog.Info("Daemon is ready.")
}

// CheckVersionMismatch checks if the client and daemon versions match and warns if they don't.
// This check is done only once per command execution.
func CheckVersionMismatch() {
	versionCheckOnce.Do(func() {
		response, err := SendCommand("VERSION")
		if err != nil {
			// Daemon not running, no need to check version
			return
		}

		if response.Data != nil {
			// Data comes back as map[string]interface{} from JSON unmarshaling
			if dataMap, ok := response.Data.(map[string]interface{}); ok {
				if daemonVersion, ok := dataMap["version"].(string); ok {
					clientVersion := core.Version

					if clientVersion != daemonVersion {
						// Use formatted versions in the warning
						clientFormatted := core.FormatVersion(clientVersion)
						daemonFormatted := core.FormatVersion(daemonVersion)
						slog.Warn(fmt.Sprintf("Version mismatch! Client %s and daemon %s versions differ.", clientFormatted, daemonFormatted))
						slog.Warn("The daemon may be running an outdated version. Run 'overseer stop' and try again.")
						versionWarned = true
					}
				}
			}
		}
	})
}

// StartDaemon starts the daemon process in the background and returns the
// exec.Cmd so callers can monitor the subprocess for early crashes.
func StartDaemon() (*exec.Cmd, error) {
	cmd := exec.Command(os.Args[0], "daemon", "--overseer-daemon="+core.ProcessTag())

	// Pass the parent PID (shell/SSH session) to the daemon
	// The daemon will monitor this PID instead of its own parent (which will be PID 1)
	// This is critical for remote mode: when you SSH in and run 'overseer start',
	// the daemon needs to monitor the SSH session, not init.
	parentPID := os.Getppid()
	cmd.Env = append(os.Environ(), fmt.Sprintf("OVERSEER_MONITOR_PID=%d", parentPID))

	// Capture stderr to a temp file for crash diagnostics.
	// IMPORTANT: Must use *os.File, not *bytes.Buffer. A Buffer creates a pipe,
	// and when the parent exits the broken pipe sends SIGPIPE to the daemon
	// on fd 2 (stderr), which Go terminates the process for by default.
	stderrFile, err := os.CreateTemp("", "overseer-daemon-stderr-*")
	if err != nil {
		return nil, fmt.Errorf("failed to create stderr capture file: %w", err)
	}
	cmd.Stderr = stderrFile

	if err := cmd.Start(); err != nil {
		stderrFile.Close()
		os.Remove(stderrFile.Name())
		return nil, fmt.Errorf("could not fork daemon process: %w", err)
	}
	return cmd, nil
}

// WaitForDaemon waits for the daemon to be ready, monitoring for early crashes.
// If the daemon process exits before becoming ready, the captured stderr is
// included in the error message so the user can see what went wrong.
func WaitForDaemon(cmd *exec.Cmd) error {
	// Clean up stderr capture file when done
	defer func() {
		if f, ok := cmd.Stderr.(*os.File); ok {
			name := f.Name()
			f.Close()
			os.Remove(name)
		}
	}()

	// Monitor the subprocess for early exit in a goroutine
	type waitResult struct {
		err error
	}
	exited := make(chan waitResult, 1)
	go func() {
		exited <- waitResult{err: cmd.Wait()}
	}()

	for range 50 {
		time.Sleep(100 * time.Millisecond)

		// Check if the process has crashed
		select {
		case result := <-exited:
			stderr := ""
			if f, ok := cmd.Stderr.(*os.File); ok {
				f.Seek(0, 0)
				data, _ := io.ReadAll(f)
				stderr = strings.TrimSpace(string(data))
			}
			if stderr != "" {
				return fmt.Errorf("daemon crashed during startup (exit status: %v):\n%s", result.err, stderr)
			}
			return fmt.Errorf("daemon crashed during startup (exit status: %v). Run 'overseer daemon' to see the error output", result.err)
		default:
			// Process still running, try connecting
		}

		if _, err := sendCommandWithTimeout("STATUS", 500*time.Millisecond); err == nil {
			return nil
		}
	}

	return fmt.Errorf("daemon was launched but socket was not created in time")
}

// WaitForDaemonStop waits for the daemon to stop
func WaitForDaemonStop() error {
	for range 20 {
		time.Sleep(100 * time.Millisecond)
		if _, err := SendCommand("STATUS"); err != nil {
			// Daemon stopped (connection failed)
			return nil
		}
	}
	return fmt.Errorf("daemon did not stop in time")
}

// LaunchDaemon starts the daemon the way this installation expects. When the
// daemon is installed as a service, the service manager is asked to start it,
// so the daemon that ends up running is the one the manager supervises and
// restarts. Otherwise the daemon is started as a detached child of this
// process. With wait set, LaunchDaemon returns once the daemon answers on its
// socket, and reports a daemon that died during startup.
func LaunchDaemon(wait bool) error {
	if st, err := service.Status(); err == nil && st.Loaded {
		// The service follows a link; make it follow this overseer before
		// asking for the start. A service still registered on a direct path
		// is left as it is and only service install can move it.
		if st.Program == service.ProgramLink(core.Config.ConfigPath) {
			if err := AdoptServiceProgram(); err != nil {
				slog.Warn(fmt.Sprintf("Could not point the service at this executable: %v", err))
			}
		}
		if err := service.Start(); err != nil {
			return fmt.Errorf("failed to start the daemon service: %w", err)
		}
		if !wait {
			return nil
		}
		return WaitForDaemonSocket()
	}

	cmd, err := StartDaemon()
	if err != nil {
		return err
	}
	if !wait {
		return nil
	}
	return WaitForDaemon(cmd)
}

// WaitForDaemonSocket waits for a daemon that something other than this
// process started, such as the service manager, to answer on its socket.
func WaitForDaemonSocket() error {
	for range 50 {
		time.Sleep(100 * time.Millisecond)
		if _, err := sendCommandWithTimeout("STATUS", 500*time.Millisecond); err == nil {
			return nil
		}
	}
	return fmt.Errorf("daemon did not answer on its socket in time")
}

// daemonReplacementTimeout bounds WaitForDaemonReplacement. It is a variable
// so tests can shorten it.
var daemonReplacementTimeout = 5 * time.Second

// DaemonPID returns the PID recorded in the daemon's PID file.
func DaemonPID() (int, error) {
	data, err := os.ReadFile(core.GetPIDFilePath())
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(strings.TrimSpace(string(data)))
}

// WaitForDaemonReplacement waits until a daemon other than previousPID answers
// on the socket. Under a service manager the replacement daemon can be up
// before the old one has finished exiting, so waiting for silence on the
// socket would either fail or mistake the old daemon for the new one.
func WaitForDaemonReplacement(previousPID int) error {
	deadline := time.Now().Add(daemonReplacementTimeout)
	for time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
		pid, err := DaemonPID()
		if err != nil || pid == previousPID {
			continue
		}
		if _, err := sendCommandWithTimeout("STATUS", 500*time.Millisecond); err == nil {
			return nil
		}
	}
	return fmt.Errorf("no replacement daemon answered within %s", daemonReplacementTimeout)
}

// AdoptServiceProgram points the service's program link at the executable
// this process was invoked through, so the daemon the service manager starts
// next is this overseer. It is what lets an upgraded install take over the
// service with a plain `overseer reload`.
func AdoptServiceProgram() error {
	exe, err := service.InvokedExecutable()
	if err != nil {
		return err
	}
	return service.PointProgramLink(service.ProgramLink(core.Config.ConfigPath), exe)
}
