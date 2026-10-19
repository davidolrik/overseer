package cmd

import (
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// startPtyReader runs readPtyToChannel on the read end of a pipe and returns
// the write end plus the channel the formatted lines arrive on.
func startPtyReader(t *testing.T) (*os.File, <-chan string) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	output := make(chan string, 100)
	var wg sync.WaitGroup
	wg.Add(1)
	go readPtyToChannel(r, output, &wg)
	t.Cleanup(func() {
		w.Close()
		wg.Wait()
		r.Close()
	})
	return w, output
}

func receiveLine(t *testing.T, output <-chan string, within time.Duration) string {
	t.Helper()
	select {
	case line := <-output:
		return line
	case <-time.After(within):
		t.Fatalf("no output line within %v", within)
		return ""
	}
}

func TestReadPtyToChannel_CompleteLineIsTaggedAndEmitted(t *testing.T) {
	w, output := startPtyReader(t)

	if _, err := w.WriteString("Connection setup done\n"); err != nil {
		t.Fatalf("write: %v", err)
	}

	line := receiveLine(t, output, time.Second)
	if !strings.Contains(line, "[output] Connection setup done") {
		t.Errorf("expected tagged line, got %q", line)
	}
	if strings.HasSuffix(line, "\n") {
		t.Errorf("newline should be stripped, got %q", line)
	}
}

func TestReadPtyToChannel_PromptWithoutNewlineIsFlushedAfterIdle(t *testing.T) {
	w, output := startPtyReader(t)

	// A script waiting on an answer prints its prompt without a newline
	if _, err := w.WriteString("Do you want to add an account manually now? [Y/n] "); err != nil {
		t.Fatalf("write: %v", err)
	}

	line := receiveLine(t, output, 3*partialLineFlushDelay)
	if !strings.Contains(line, "[output] Do you want to add an account manually now? [Y/n] ") {
		t.Errorf("expected the prompt to be flushed, got %q", line)
	}

	// Text that completes the line later arrives as its own line
	if _, err := w.WriteString("n\n"); err != nil {
		t.Fatalf("write: %v", err)
	}
	line = receiveLine(t, output, time.Second)
	if !strings.HasSuffix(line, "[output] n") {
		t.Errorf("expected the rest of the line on its own, got %q", line)
	}
}

func TestReadPtyToChannel_PartialLineIsFlushedWhenPtyCloses(t *testing.T) {
	w, output := startPtyReader(t)

	if _, err := w.WriteString("exiting"); err != nil {
		t.Fatalf("write: %v", err)
	}
	w.Close()

	line := receiveLine(t, output, time.Second)
	if !strings.HasSuffix(line, "[output] exiting") {
		t.Errorf("expected trailing text to be flushed on close, got %q", line)
	}
}
