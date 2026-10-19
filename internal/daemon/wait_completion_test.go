package daemon

import (
	"context"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestWaitForCompletion_Success(t *testing.T) {
	quietLogger(t)

	cm := NewCompanionManager()

	cmd := exec.Command("true")
	if err := cmd.Start(); err != nil {
		t.Fatalf("failed to start process: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	proc := &CompanionProcess{
		Name:   "test-comp",
		Cmd:    cmd,
		ctx:    ctx,
		cancel: cancel,
	}

	err := cm.waitForCompletion(proc, 5*time.Second, nil)
	if err != nil {
		t.Errorf("expected nil error for successful command, got: %v", err)
	}
}

func TestWaitForCompletion_Failure(t *testing.T) {
	quietLogger(t)

	cm := NewCompanionManager()

	cmd := exec.Command("false")
	if err := cmd.Start(); err != nil {
		t.Fatalf("failed to start process: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	proc := &CompanionProcess{
		Name:   "test-comp",
		Cmd:    cmd,
		ctx:    ctx,
		cancel: cancel,
	}

	err := cm.waitForCompletion(proc, 5*time.Second, nil)
	if err == nil {
		t.Fatal("expected error for failed command")
	}
	if !strings.Contains(err.Error(), "exited with error") {
		t.Errorf("expected 'exited with error' message, got: %v", err)
	}
}

func TestWaitForCompletion_Timeout(t *testing.T) {
	quietLogger(t)

	cm := NewCompanionManager()

	cmd := exec.Command("sleep", "60")
	if err := cmd.Start(); err != nil {
		t.Fatalf("failed to start process: %v", err)
	}
	t.Cleanup(func() { cmd.Process.Kill() })

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	proc := &CompanionProcess{
		Name:   "test-comp",
		Cmd:    cmd,
		ctx:    ctx,
		cancel: cancel,
	}

	err := cm.waitForCompletion(proc, 200*time.Millisecond, nil)
	if err == nil {
		t.Fatal("expected timeout error")
	}
	if !strings.Contains(err.Error(), "timeout") {
		t.Errorf("expected 'timeout' message, got: %v", err)
	}
}

func TestWaitForCompletion_ContextCancelled(t *testing.T) {
	quietLogger(t)

	cm := NewCompanionManager()

	cmd := exec.Command("sleep", "60")
	if err := cmd.Start(); err != nil {
		t.Fatalf("failed to start process: %v", err)
	}
	t.Cleanup(func() { cmd.Process.Kill() })

	ctx, cancel := context.WithCancel(context.Background())

	proc := &CompanionProcess{
		Name:   "test-comp",
		Cmd:    cmd,
		ctx:    ctx,
		cancel: cancel,
	}

	// Cancel context after a short delay
	go func() {
		time.Sleep(100 * time.Millisecond)
		cancel()
	}()

	err := cm.waitForCompletion(proc, 10*time.Second, nil)
	if err == nil {
		t.Fatal("expected cancellation error")
	}
	if !strings.Contains(err.Error(), "cancelled") {
		t.Errorf("expected 'cancelled' message, got: %v", err)
	}
}

func TestWaitForCompletion_ForwardsOutputWhileWaiting(t *testing.T) {
	quietLogger(t)

	cm := NewCompanionManager()
	broadcaster := NewLogBroadcaster(100)

	cmd := exec.Command("sleep", "0.3")
	if err := cmd.Start(); err != nil {
		t.Fatalf("failed to start process: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	proc := &CompanionProcess{
		Name:   "test-comp",
		Cmd:    cmd,
		output: broadcaster,
		ctx:    ctx,
		cancel: cancel,
	}

	var mu sync.Mutex
	var seen []string
	onLine := func(line string) {
		mu.Lock()
		defer mu.Unlock()
		seen = append(seen, line)
	}

	stamp := time.Now().Format("2006-01-02 15:04:05")
	go func() {
		time.Sleep(50 * time.Millisecond)
		broadcaster.Broadcast(stamp + " [output] adding route\n")
	}()

	if err := cm.waitForCompletion(proc, 5*time.Second, onLine); err != nil {
		t.Fatalf("expected nil error, got: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 1 || !strings.Contains(seen[0], "adding route") {
		t.Errorf("expected the line printed during the wait to be forwarded, got %q", seen)
	}
}

func TestWaitForCompletion_NoOutputBroadcasterIsFine(t *testing.T) {
	quietLogger(t)

	cm := NewCompanionManager()

	cmd := exec.Command("true")
	if err := cmd.Start(); err != nil {
		t.Fatalf("failed to start process: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	proc := &CompanionProcess{Name: "test-comp", Cmd: cmd, ctx: ctx, cancel: cancel}

	if err := cm.waitForCompletion(proc, 5*time.Second, func(string) {}); err != nil {
		t.Errorf("expected nil error without a broadcaster, got: %v", err)
	}
}
