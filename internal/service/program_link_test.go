package service

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestProgramLink_LivesInTheConfigDirectory(t *testing.T) {
	if got := ProgramLink("/Users/me/.config/overseer"); got != "/Users/me/.config/overseer/bin/overseer" {
		t.Errorf("ProgramLink = %q", got)
	}
}

func TestPointProgramLink_CreatesTheLinkAndItsDirectory(t *testing.T) {
	dir := t.TempDir()
	link := ProgramLink(dir)

	if err := PointProgramLink(link, "/opt/homebrew/bin/overseer"); err != nil {
		t.Fatalf("PointProgramLink: %v", err)
	}
	target, err := os.Readlink(link)
	if err != nil || target != "/opt/homebrew/bin/overseer" {
		t.Errorf("link -> %q, %v; want /opt/homebrew/bin/overseer", target, err)
	}
}

func TestPointProgramLink_ReplacesAnExistingLink(t *testing.T) {
	dir := t.TempDir()
	link := ProgramLink(dir)
	if err := PointProgramLink(link, "/old/overseer"); err != nil {
		t.Fatal(err)
	}

	if err := PointProgramLink(link, "/new/overseer"); err != nil {
		t.Fatalf("PointProgramLink (replace): %v", err)
	}
	if target, _ := os.Readlink(link); target != "/new/overseer" {
		t.Errorf("link -> %q, want /new/overseer", target)
	}
	if entries, _ := os.ReadDir(filepath.Dir(link)); len(entries) != 1 {
		t.Errorf("replacement left extra files behind: %v", entries)
	}
}

func TestPointProgramLink_RefusesToPointAtItself(t *testing.T) {
	dir := t.TempDir()
	link := ProgramLink(dir)

	if err := PointProgramLink(link, link); err == nil {
		t.Fatal("a link pointing at itself would loop; expected an error")
	}
}

func TestPointProgramLink_RequiresAnAbsoluteTarget(t *testing.T) {
	link := ProgramLink(t.TempDir())
	if err := PointProgramLink(link, "bin/overseer"); err == nil {
		t.Fatal("a relative target would resolve against the link's directory; expected an error")
	}
}

func TestInvokedExecutable_IsAbsoluteAndNamesThisProcess(t *testing.T) {
	exe, err := InvokedExecutable()
	if err != nil {
		t.Fatalf("InvokedExecutable: %v", err)
	}
	if !filepath.IsAbs(exe) {
		t.Errorf("not absolute: %q", exe)
	}
	if filepath.Base(exe) != filepath.Base(os.Args[0]) {
		t.Errorf("InvokedExecutable = %q, does not name %q", exe, os.Args[0])
	}
	if strings.Contains(exe, "/./") || strings.Contains(exe, "/../") {
		t.Errorf("not cleaned: %q", exe)
	}
}
