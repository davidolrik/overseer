package cmd

import "testing"

func TestServiceCommand_HasInstallUninstallAndStatus(t *testing.T) {
	root := NewRootCommand()
	svc, _, err := root.Find([]string{"service"})
	if err != nil || svc == nil || svc.Name() != "service" {
		t.Fatalf("root command has no 'service' subcommand: %v", err)
	}
	for _, name := range []string{"install", "uninstall", "status"} {
		sub, _, err := svc.Find([]string{name})
		if err != nil || sub == nil || sub.Name() != name {
			t.Errorf("service has no %q subcommand: %v", name, err)
		}
	}
}
