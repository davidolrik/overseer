package daemon

import (
	"encoding/json"
	"net"
	"os"
	"testing"
	"time"

	"go.olrik.dev/overseer/internal/core"
)

// serveStatusForever answers every connection with a valid Response, so the
// client sees a daemon that is up for as long as the listener lives.
func serveStatusForever(listener net.Listener) {
	for {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		go func(c net.Conn) {
			defer c.Close()
			buf := make([]byte, 1024)
			c.Read(buf)
			data, _ := json.Marshal(Response{Messages: []ResponseMessage{{Message: "OK", Status: "INFO"}}})
			c.Write(data)
		}(conn)
	}
}

func TestDaemonPID_ReadsThePIDFile(t *testing.T) {
	quietLogger(t)
	setupSocketServer(t)
	os.WriteFile(core.GetPIDFilePath(), []byte("4242\n"), 0o644)

	pid, err := DaemonPID()
	if err != nil || pid != 4242 {
		t.Fatalf("DaemonPID() = %d, %v; want 4242", pid, err)
	}
}

func TestWaitForDaemonReplacement_ReturnsOnceANewDaemonAnswers(t *testing.T) {
	quietLogger(t)
	listener := setupSocketServer(t)
	go serveStatusForever(listener)
	os.WriteFile(core.GetPIDFilePath(), []byte("111"), 0o644)

	// The old daemon keeps answering for a while, then the replacement takes
	// over the socket and writes its own PID.
	go func() {
		time.Sleep(300 * time.Millisecond)
		os.WriteFile(core.GetPIDFilePath(), []byte("222"), 0o644)
	}()

	start := time.Now()
	if err := WaitForDaemonReplacement(111); err != nil {
		t.Fatalf("WaitForDaemonReplacement: %v", err)
	}
	if time.Since(start) < 250*time.Millisecond {
		t.Error("returned before the PID changed, so it accepted the old daemon as the replacement")
	}
}

func TestWaitForDaemonReplacement_GivesUpWhenThePIDNeverChanges(t *testing.T) {
	quietLogger(t)
	listener := setupSocketServer(t)
	go serveStatusForever(listener)
	os.WriteFile(core.GetPIDFilePath(), []byte("111"), 0o644)

	old := daemonReplacementTimeout
	daemonReplacementTimeout = 400 * time.Millisecond
	t.Cleanup(func() { daemonReplacementTimeout = old })

	if err := WaitForDaemonReplacement(111); err == nil {
		t.Fatal("expected an error when the same daemon keeps answering")
	}
}
