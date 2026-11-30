package daemon

import (
	"testing"

	"go.olrik.dev/overseer/internal/core"
)

func newHandoverTestDaemon(t *testing.T) *Daemon {
	t.Helper()
	quietLoggerIPC(t)
	oldConfig := core.Config
	t.Cleanup(func() { core.Config = oldConfig })
	core.Config = &core.Configuration{ConfigPath: t.TempDir()}
	return &Daemon{
		tunnels:       make(map[string]Tunnel),
		askpassTokens: make(map[string]string),
		logBroadcast:  NewLogBroadcaster(100),
		companionMgr:  NewCompanionManager(),
	}
}

func TestHandover_ArmsTheNextTerminationToPreserveTunnels(t *testing.T) {
	d := newHandoverTestDaemon(t)
	if d.handoverArmed() {
		t.Fatal("a fresh daemon must not be armed for handover")
	}

	resp := sendIPCCommand(t, d, "HANDOVER")

	if len(resp.Messages) == 0 || resp.Messages[0].Status != "INFO" {
		t.Fatalf("expected an INFO acknowledgement, got %+v", resp.Messages)
	}
	if !d.handoverArmed() {
		t.Error("HANDOVER must arm the daemon so the following SIGTERM leaves tunnels running")
	}
}

func TestTerminationPreservesTunnels_OnlyWhenArmed(t *testing.T) {
	d := newHandoverTestDaemon(t)
	if d.terminationPreservesTunnels() {
		t.Error("an unarmed daemon must shut tunnels down on termination")
	}
	sendIPCCommand(t, d, "HANDOVER")
	if !d.terminationPreservesTunnels() {
		t.Error("an armed daemon must leave tunnels running on termination")
	}
}
