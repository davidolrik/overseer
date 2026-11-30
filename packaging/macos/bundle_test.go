//go:build darwin

// Package macos has no Go code of its own; these tests exercise bundle.sh,
// the script that turns the built executable into Overseer.app, with the
// macOS tools it relies on (plutil, sips, iconutil).
package macos

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// fakeBuild lays out what goreleaser hands the script: an executable at
// <dist>/<build>/Overseer.app/Contents/MacOS/overseer. The executable is an
// empty file; the script never runs it.
func fakeBuild(t *testing.T) (dist, binary string) {
	t.Helper()
	dist = t.TempDir()
	binary = filepath.Join(dist, "darwin-arm64_darwin_arm64_v8.0", "Overseer.app", "Contents", "MacOS", "overseer")
	if err := os.MkdirAll(filepath.Dir(binary), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(binary, []byte{}, 0o755); err != nil {
		t.Fatal(err)
	}
	return dist, binary
}

// runBundle runs bundle.sh with a minimal environment, so credentials from
// the developer's shell cannot leak into the test.
func runBundle(t *testing.T, binary, snapshot string, extraEnv ...string) (string, error) {
	t.Helper()
	cmd := exec.Command("/bin/sh", "bundle.sh", binary, "1.2.3-test", "1.2.3", "darwin", "arm64", snapshot)
	cmd.Env = append([]string{
		"PATH=/usr/bin:/bin:/usr/sbin:/sbin",
		"HOME=" + t.TempDir(),
		"TMPDIR=" + t.TempDir(),
	}, extraEnv...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func TestBundle_ReleaseWithoutNotarizationCredentialsIsRefused(t *testing.T) {
	dist, binary := fakeBuild(t)

	out, err := runBundle(t, binary, "false")
	if err == nil {
		t.Fatalf("a release build without credentials must fail; output:\n%s", out)
	}
	if !strings.Contains(out, "signed and notarized") {
		t.Errorf("error should say why; got:\n%s", out)
	}
	if _, statErr := os.Stat(filepath.Join(dist, "app-darwin-arm64")); !os.IsNotExist(statErr) {
		t.Error("a refused release must not leave a bundle in dist/app-darwin-arm64")
	}
}

func TestBundle_ReleaseWithSigningButNoNotarizationIsRefused(t *testing.T) {
	_, binary := fakeBuild(t)

	out, err := runBundle(t, binary, "false", "CODESIGN_IDENTITY=Developer ID Application: Test")
	if err == nil {
		t.Fatalf("a signed but un-notarized release must fail; output:\n%s", out)
	}
}

func TestBundle_SnapshotWithoutCredentialsBuildsAnUnsignedBundle(t *testing.T) {
	dist, binary := fakeBuild(t)

	out, err := runBundle(t, binary, "true")
	if err != nil {
		t.Fatalf("snapshot build failed: %v\n%s", err, out)
	}

	app := filepath.Join(dist, "app-darwin-arm64", "Overseer.app")
	for _, rel := range []string{
		"Contents/Info.plist",
		"Contents/PkgInfo",
		"Contents/MacOS/overseer",
		"Contents/Resources/Overseer.icns",
	} {
		if _, err := os.Stat(filepath.Join(app, rel)); err != nil {
			t.Errorf("bundle is missing %s: %v", rel, err)
		}
	}

	version, err := exec.Command("/usr/bin/plutil", "-extract", "CFBundleShortVersionString", "raw", filepath.Join(app, "Contents/Info.plist")).Output()
	if err != nil {
		t.Fatalf("plutil: %v", err)
	}
	if got := strings.TrimSpace(string(version)); got != "1.2.3-test" {
		t.Errorf("CFBundleShortVersionString = %q, want 1.2.3-test", got)
	}
	if !strings.Contains(out, "Skipping code signing") || !strings.Contains(out, "Skipping notarization") {
		t.Errorf("snapshot should report the skipped steps; got:\n%s", out)
	}
}
