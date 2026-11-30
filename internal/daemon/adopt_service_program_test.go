package daemon

import (
	"os"
	"path/filepath"
	"testing"

	"go.olrik.dev/overseer/internal/core"
	"go.olrik.dev/overseer/internal/service"
)

func TestAdoptServiceProgram_PointsTheLinkAtThisExecutable(t *testing.T) {
	dir := t.TempDir()
	oldConfig := core.Config
	t.Cleanup(func() { core.Config = oldConfig })
	core.Config = &core.Configuration{ConfigPath: dir}

	if err := AdoptServiceProgram(); err != nil {
		t.Fatalf("AdoptServiceProgram: %v", err)
	}

	target, err := os.Readlink(service.ProgramLink(dir))
	if err != nil {
		t.Fatalf("program link was not created: %v", err)
	}
	want, _ := service.InvokedExecutable()
	if target != want {
		t.Errorf("link -> %q, want this executable %q", target, want)
	}
	if filepath.Base(target) != filepath.Base(os.Args[0]) {
		t.Errorf("link -> %q does not name the running test binary", target)
	}
}
