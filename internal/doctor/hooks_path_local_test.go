package doctor

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestHooksPathChecksReadLocalConfig(t *testing.T) {
	tests := []struct {
		name     string
		local    string // core.hooksPath in the repo config, if any
		override string // command-scope core.hooksPath
		want     CheckStatus
	}{
		{name: "set locally", local: ".githooks", override: "", want: StatusOK},
		{name: "set locally, overridden for this process", local: ".githooks", override: "/dev/null", want: StatusOK},
		{name: "unset locally, present only for this process", override: ".githooks", want: StatusWarning},
		{name: "unset", want: StatusWarning},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("GIT_CONFIG_COUNT", "0")
			t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
			town := t.TempDir()
			clone := filepath.Join(town, "myrig", "mayor", "rig")
			if err := os.MkdirAll(filepath.Join(clone, ".githooks"), 0o755); err != nil {
				t.Fatal(err)
			}
			if out, err := exec.Command("git", "init", "-q", clone).CombinedOutput(); err != nil {
				t.Fatalf("git init: %v\n%s", err, out)
			}
			if tt.local != "" {
				if out, err := exec.Command("git", "-C", clone, "config", "core.hooksPath", tt.local).CombinedOutput(); err != nil {
					t.Fatalf("git config: %v\n%s", err, out)
				}
			}
			// findAllRigs recognizes a rig by its role directories.
			if err := os.MkdirAll(filepath.Join(town, "myrig", "witness"), 0o755); err != nil {
				t.Fatal(err)
			}
			if tt.override != "" {
				t.Setenv("GIT_CONFIG_COUNT", "1")
				t.Setenv("GIT_CONFIG_KEY_0", "core.hooksPath")
				t.Setenv("GIT_CONFIG_VALUE_0", tt.override)
			}
			ctx := &CheckContext{TownRoot: town, RigName: "myrig"}
			for _, check := range []Check{NewHooksPathConfiguredCheck(), NewHooksPathAllRigsCheck()} {
				if got := check.Run(ctx); got.Status != tt.want {
					t.Errorf("%s: status = %v (%s), want %v", check.Name(), got.Status, got.Message, tt.want)
				}
			}
		})
	}
}
