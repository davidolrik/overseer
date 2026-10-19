package daemon

import (
	"bufio"
	"encoding/json"
	"log/slog"
	"testing"
)

func TestSendCommandStreaming_DebugStatusIsLoggedAtDebugLevel(t *testing.T) {
	h := recordLogs(t)
	listener := setupSocketServer(t)

	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		bufio.NewReader(conn).ReadString('\n') // consume the command

		for _, m := range []ResponseMessage{
			{Message: "Starting companion 'vpn'...", Status: "INFO"},
			{Message: "[vpn] Do you want to add an account manually now? [Y/n]", Status: "DEBUG"},
		} {
			data, _ := json.Marshal(m)
			conn.Write(append(data, '\n'))
		}
	}()

	if err := SendCommandStreaming("SSH_CONNECT my-tunnel"); err != nil {
		t.Fatalf("expected nil error, got: %v", err)
	}

	got := h.Records()
	if len(got) != 2 {
		t.Fatalf("expected 2 records, got %d: %+v", len(got), got)
	}
	if got[0].Level != slog.LevelInfo {
		t.Errorf("INFO status should log at info, got %v", got[0].Level)
	}
	if got[1].Level != slog.LevelDebug {
		t.Errorf("DEBUG status should log at debug, got %v", got[1].Level)
	}
	if got[1].Message != "[vpn] Do you want to add an account manually now? [Y/n]" {
		t.Errorf("unexpected message %q", got[1].Message)
	}
}
