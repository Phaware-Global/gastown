package witness

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/steveyegge/gastown/internal/beads"
)

// scanOnePolecat runs a full zombie scan over a town holding one polecat with a
// dead session, whose agent bead has the given state, hook and labels. It
// returns the result and the bead writes the scan made.
func scanOnePolecat(t *testing.T, state, hook string, labels []string, opts DetectZombieOptions) (*DetectZombiePolecatsResult, []string) {
	t.Helper()
	installFakeTmuxNoServer(t)
	return scanTown(t, state, hook, labels, opts)
}

// scanTown is scanOnePolecat without choosing the fake tmux.
func scanTown(t *testing.T, state, hook string, labels []string, opts DetectZombieOptions) (*DetectZombiePolecatsResult, []string) {
	t.Helper()
	root := t.TempDir()
	for _, dir := range []string{"mayor", "testrig/polecats/scavenger"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "mayor", "town.json"), []byte(`{"name":"test"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	var writes []string
	bd, _ := mockBd(
		func(args []string) (string, error) {
			if args[0] != "show" {
				return "[]", nil
			}
			if args[1] == "test-task" {
				return `[{"status":"hooked"}]`, nil
			}
			data, err := json.Marshal([]map[string]any{{"agent_state": state, "hook_bead": hook, "labels": labels}})
			return string(data), err
		},
		func(args []string) error {
			writes = append(writes, strings.Join(args, " "))
			return nil
		},
	)
	return DetectZombiePolecatsWithOptions(bd, root, "testrig", nil, opts), writes
}

// Not parallel: overrides package-level seams.
func TestDetectZombiePolecats_RestartHoldLabel(t *testing.T) {
	restarts, stops := stubRestartSeams(t, []*beads.Issue{{ID: "test-task"}}, nil)

	res, writes := scanOnePolecat(t, "working", "test-task", []string{beads.LabelRestartHold}, DetectZombieOptions{})

	if *restarts != 0 || *stops != 0 || len(writes) != 0 {
		t.Errorf("held polecat was touched: restarts=%d stops=%d writes=%v", *restarts, *stops, writes)
	}
	if len(res.Zombies) != 1 || !res.Zombies[0].Held {
		t.Fatalf("zombies = %+v, want one marked held", res.Zombies)
	}
	if len(res.ConvoyFailures) != 0 {
		t.Errorf("a held zombie counted as a convoy failure: %+v", res.ConvoyFailures)
	}
}

// Not parallel: overrides package-level seams.
func TestDetectZombiePolecats_DoneIntentNeedsWork(t *testing.T) {
	old := fmt.Sprintf("done-intent:DEFERRED:%d", time.Now().Add(-48*time.Hour).Unix())
	work := []*beads.Issue{{ID: "test-task"}}
	for _, tt := range []struct {
		name         string
		state        string
		hooked       []*beads.Issue
		noRestart    bool
		wantRestarts int
		wantCleared  bool
	}{
		{name: "idle agent, empty hook", state: "idle", wantCleared: true},
		{name: "active agent, empty hook", state: "working", wantCleared: true},
		{name: "empty hook, detect only", state: "idle", noRestart: true},
		{name: "assigned work", state: "idle", hooked: work, wantRestarts: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			restarts, _ := stubRestartSeams(t, tt.hooked, nil)

			res, writes := scanOnePolecat(t, tt.state, "", []string{old}, DetectZombieOptions{NoRestart: tt.noRestart})

			if *restarts != tt.wantRestarts {
				t.Errorf("restarts = %d, want %d (%+v)", *restarts, tt.wantRestarts, res.Zombies)
			}
			cleared := strings.Contains(strings.Join(writes, "\n"), "--remove-label="+old)
			if cleared != tt.wantCleared {
				t.Errorf("label cleared = %v, want %v (writes %v)", cleared, tt.wantCleared, writes)
			}
		})
	}
}

// installFakeTmuxDeadAgent fakes a tmux whose sessions exist with no agent in
// them.
func installFakeTmuxDeadAgent(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell stub")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "tmux"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil { //nolint:gosec // G306: test stub must be executable
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// A live session is not "stuck in done" on the strength of a label left behind
// by a polecat that has no work.
//
// Not parallel: overrides package-level seams.
func TestDetectZombiePolecats_LiveSessionIgnoresDoneIntentWithoutWork(t *testing.T) {
	installFakeTmuxDeadAgent(t)
	stubRestartSeams(t, nil, nil)
	old := fmt.Sprintf("done-intent:DEFERRED:%d", time.Now().Add(-48*time.Hour).Unix())

	res, writes := scanTown(t, "working", "", []string{old}, DetectZombieOptions{})

	if len(res.Zombies) != 1 || res.Zombies[0].Classification != ZombieAgentDeadInSession {
		t.Errorf("zombies = %+v, want one %s", res.Zombies, ZombieAgentDeadInSession)
	}
	if !strings.Contains(strings.Join(writes, "\n"), "--remove-label="+old) {
		t.Errorf("stale done-intent not cleared: %v", writes)
	}
}
