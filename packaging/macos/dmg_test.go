//go:build darwin

package macos

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// fakeApp is a minimal bundle for dmg.sh to package.
func fakeApp(t *testing.T) string {
	t.Helper()
	app := filepath.Join(t.TempDir(), "Overseer.app")
	if err := os.MkdirAll(filepath.Join(app, "Contents", "MacOS"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(app, "Contents", "MacOS", "overseer"), []byte{}, 0o755); err != nil {
		t.Fatal(err)
	}
	return app
}

func runDMG(t *testing.T, app, out, snapshot string) (string, error) {
	t.Helper()
	cmd := exec.Command("/bin/sh", "dmg.sh", app, out, snapshot)
	cmd.Env = []string{
		"PATH=/usr/bin:/bin:/usr/sbin:/sbin",
		"HOME=" + t.TempDir(),
		"TMPDIR=" + t.TempDir(),
	}
	outb, err := cmd.CombinedOutput()
	return string(outb), err
}

func TestDMG_SnapshotImageHoldsTheAppAndAnApplicationsLink(t *testing.T) {
	app := fakeApp(t)
	dmg := filepath.Join(t.TempDir(), "overseer.dmg")

	out, err := runDMG(t, app, dmg, "true")
	if err != nil {
		t.Fatalf("dmg.sh failed: %v\n%s", err, out)
	}

	mount := t.TempDir()
	if attach, err := exec.Command("/usr/bin/hdiutil", "attach", "-nobrowse", "-readonly", "-mountpoint", mount, dmg).CombinedOutput(); err != nil {
		t.Fatalf("hdiutil attach: %v\n%s", err, attach)
	}
	t.Cleanup(func() { exec.Command("/usr/bin/hdiutil", "detach", mount, "-force").Run() })

	if _, err := os.Stat(filepath.Join(mount, "Overseer.app", "Contents", "MacOS", "overseer")); err != nil {
		t.Errorf("image does not hold the app: %v", err)
	}
	link, err := os.Readlink(filepath.Join(mount, "Applications"))
	if err != nil || link != "/Applications" {
		t.Errorf("Applications link = %q, %v; want /Applications", link, err)
	}
	if !strings.Contains(out, "Skipping") {
		t.Errorf("snapshot should report skipped signing and notarization; got:\n%s", out)
	}
}

func TestDMG_ReleaseWithoutCredentialsIsRefused(t *testing.T) {
	app := fakeApp(t)
	dmg := filepath.Join(t.TempDir(), "overseer.dmg")

	out, err := runDMG(t, app, dmg, "false")
	if err == nil {
		t.Fatalf("a release image without credentials must fail; output:\n%s", out)
	}
	if _, statErr := os.Stat(dmg); !os.IsNotExist(statErr) {
		t.Error("a refused release must not leave an image behind")
	}
}
