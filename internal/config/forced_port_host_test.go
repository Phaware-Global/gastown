package config

import (
	"testing"

	"github.com/steveyegge/gastown/internal/doltport"
)

func TestForcedDoltPortForcesAgentHost(t *testing.T) {
	t.Setenv("GT_DOLT_HOST", "192.0.2.1")
	t.Setenv("BEADS_DOLT_SERVER_HOST", "192.0.2.1")
	t.Setenv(doltport.ForceEnv, "4001")
	env := AgentEnv(AgentEnvConfig{Role: "witness", Rig: "somerig", TownRoot: t.TempDir()})
	for key, want := range doltport.Env() {
		if got, ok := env[key]; !ok || got != want {
			t.Errorf("%s = %q (set %v), want %q", key, got, ok, want)
		}
	}
}
