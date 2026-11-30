package cmd

import (
	"os"
	"path/filepath"
	"testing"
)

// namedTargetTown builds a town whose rig "testrig" runs on the given backend,
// with a live polecat "toast" that sling can resolve by name.
func namedTargetTown(t *testing.T, execution string) string {
	t.Helper()
	town := t.TempDir()
	settings := `{"type":"rig-settings","version":1}`
	if execution != "" {
		settings = `{"type":"rig-settings","version":1,"execution":` + execution + `}`
	}
	for rel, body := range map[string]string{
		"mayor/town.json":              `{"type":"town","version":2,"name":"test"}`,
		"mayor/rigs.json":              `{"version":1,"rigs":{"testrig":{"git_url":"file:///nowhere"}}}`,
		"testrig/config.json":          `{"type":"rig","version":1,"name":"testrig"}`,
		"testrig/settings/config.json": settings,
		"testrig/polecats/toast/.keep": "",
	} {
		path := filepath.Join(town, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return town
}

func TestResolveTargetProvisionsNamedRemotePolecat(t *testing.T) {
	const socket = `{"backend":"socket"}`
	cases := []struct {
		name      string
		execution string
		opts      ResolveTargetOptions
		want      bool
	}{
		{"socket rig", socket, ResolveTargetOptions{HookBead: "gt-abc"}, true},
		{"local rig keeps its session", "", ResolveTargetOptions{HookBead: "gt-abc"}, false},
		{"polecat already holds the bead", socket, ResolveTargetOptions{HookBead: "gt-abc", TargetHoldsBead: true}, false},
		{"no bead to name a branch for", socket, ResolveTargetOptions{}, false},
		{"dry run", socket, ResolveTargetOptions{HookBead: "gt-abc", DryRun: true}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			town := namedTargetTown(t, tc.execution)
			t.Setenv("TMUX_PANE", "")
			prevSpawn, prevResolve, prevGate := spawnPolecatForSling, resolveTargetAgentFn, namedPolecatRestartCheck
			t.Cleanup(func() {
				spawnPolecatForSling, resolveTargetAgentFn, namedPolecatRestartCheck = prevSpawn, prevResolve, prevGate
			})
			resolveTargetAgentFn = func(string) (string, string, string, error) {
				return "testrig/polecats/toast", "%1", town, nil
			}
			namedPolecatRestartCheck = func(string, string, string) error { return nil }
			var got *SlingSpawnOptions
			spawnPolecatForSling = func(rigName string, opts SlingSpawnOptions) (*SpawnedPolecatInfo, error) {
				got = &opts
				return &SpawnedPolecatInfo{RigName: rigName, PolecatName: "toast", ClonePath: town}, nil
			}

			opts := tc.opts
			opts.TownRoot, opts.NoBoot = town, true
			resolved, err := resolveTarget("testrig/toast", opts)
			if err != nil {
				t.Fatalf("resolveTarget: %v", err)
			}
			if !tc.want {
				if got != nil || resolved.NewPolecatInfo != nil || resolved.Pane != "%1" {
					t.Fatalf("live session should be kept: spawn opts %+v, resolved %+v", got, resolved)
				}
				return
			}
			if got == nil {
				t.Fatalf("no work branch provisioned; sling only hooks the bead (resolved %+v)", resolved)
			}
			if got.Polecat != "toast" || got.HookBead != "gt-abc" {
				t.Fatalf("spawn opts = %+v, want polecat toast for gt-abc", got)
			}
			// A new session is what moves the worker onto the branch, so the old
			// pane must not be nudged.
			if resolved.NewPolecatInfo == nil || resolved.Pane != "" || !resolved.HookSetAtomically {
				t.Fatalf("resolved = %+v, want a deferred session start", resolved)
			}
		})
	}
}
