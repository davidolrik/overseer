package daemon

import (
	"bytes"
	"log/slog"
	"regexp"
	"strings"
	"testing"
)

func TestDaemonLogHandler_ManagedKeepsTheServiceLogQuietAndPlain(t *testing.T) {
	var stderr, broadcast bytes.Buffer
	logger := slog.New(newDaemonLogHandler(&stderr, &broadcast, true))

	logger.Debug("chatter")
	logger.Info("event")

	if strings.Contains(stderr.String(), "chatter") {
		t.Errorf("debug output reached the service log:\n%s", stderr.String())
	}
	if !strings.Contains(stderr.String(), "event") {
		t.Errorf("info output missing from the service log:\n%s", stderr.String())
	}
	if strings.Contains(stderr.String(), "\x1b[") {
		t.Errorf("colour codes in the service log:\n%q", stderr.String())
	}
	if !strings.Contains(broadcast.String(), "chatter") {
		t.Errorf("connected log clients lost debug output:\n%s", broadcast.String())
	}
}

func TestDaemonLogHandler_StandaloneStreamsEverythingToBoth(t *testing.T) {
	var stderr, broadcast bytes.Buffer
	logger := slog.New(newDaemonLogHandler(&stderr, &broadcast, false))

	logger.Debug("chatter")

	if !strings.Contains(stderr.String(), "chatter") {
		t.Errorf("debug output missing from stderr:\n%s", stderr.String())
	}
	if !strings.Contains(broadcast.String(), "chatter") {
		t.Errorf("debug output missing from the broadcaster:\n%s", broadcast.String())
	}
}

func TestDaemonLogHandler_ManagedHonoursAttrsAndGroups(t *testing.T) {
	var stderr, broadcast bytes.Buffer
	logger := slog.New(newDaemonLogHandler(&stderr, &broadcast, true)).With("tunnel", "zero").WithGroup("ssh")

	logger.Warn("exited", "code", 255)

	// The broadcast stream is coloured, so strip the escape sequences before
	// looking for the key=value pairs.
	for name, out := range map[string]string{"stderr": stderr.String(), "broadcast": stripANSI(broadcast.String())} {
		if !strings.Contains(out, "tunnel=zero") || !strings.Contains(out, "ssh.code=255") {
			t.Errorf("%s lost attrs or group:\n%s", name, out)
		}
	}
}

var ansiSequence = regexp.MustCompile("\x1b\\[[0-9;]*m")

func stripANSI(s string) string {
	return ansiSequence.ReplaceAllString(s, "")
}
