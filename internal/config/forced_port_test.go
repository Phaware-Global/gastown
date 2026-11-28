package config

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/steveyegge/gastown/internal/doltport"
)

func TestForcedDoltPortOutranksTownConfig(t *testing.T) {
	town := t.TempDir()
	if err := os.MkdirAll(filepath.Join(town, ".dolt-data"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(town, ".dolt-data", "config.yaml"), []byte("listener:\n  port: 4000\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GT_DOLT_PORT", "5000")
	t.Setenv("BEADS_DOLT_PORT", "5000")
	for _, tc := range []struct {
		forced     string
		townRoot   string
		wantInTown int // from resolveDoltPort
		wantAgent  string
	}{
		{forced: "", townRoot: town, wantInTown: 4000, wantAgent: "4000"},
		{forced: "abc", townRoot: town, wantInTown: 1, wantAgent: "1"},
		{forced: "1", townRoot: town, wantInTown: 1, wantAgent: "1"},
		// Without a town root the inherited variables are the only other source.
		{forced: "", wantAgent: "5000"},
		{forced: "1", wantAgent: "1"},
	} {
		t.Setenv(doltport.ForceEnv, tc.forced)
		if tc.townRoot != "" {
			if got := resolveDoltPort(tc.townRoot); got != tc.wantInTown {
				t.Errorf("forced %q: resolveDoltPort = %s, want %d", tc.forced, strconv.Itoa(got), tc.wantInTown)
			}
		}
		env := AgentEnv(AgentEnvConfig{Role: "polecat", TownRoot: tc.townRoot})
		for _, name := range []string{"GT_DOLT_PORT", "BEADS_DOLT_PORT"} {
			if env[name] != tc.wantAgent {
				t.Errorf("forced %q, town %q: %s = %q, want %q", tc.forced, tc.townRoot, name, env[name], tc.wantAgent)
			}
		}
	}
}

// A child must see a malformed value as it is, so that it refuses to run too.
func TestAgentEnvPassesForcedDoltPortThrough(t *testing.T) {
	for _, value := range []string{"abc", "99999", " 4000 ", "4000"} {
		t.Setenv(doltport.ForceEnv, value)
		if got := AgentEnv(AgentEnvConfig{Role: "polecat"})[doltport.ForceEnv]; got != value {
			t.Errorf("%s = %q in the child, want %q", doltport.ForceEnv, got, value)
		}
	}
}
