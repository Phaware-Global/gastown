package witness

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/steveyegge/gastown/internal/polecat"
	"github.com/steveyegge/gastown/internal/session"
)

const fakeTrustDialog = "Quick safety check: Is this a project you trust?\n❯ 1. Yes, I trust this folder\n  2. No, exit\n"

// installFakeTmuxQuietAgent fakes a live agent session, created an hour ago and
// quiet since, showing pane. It returns a reader of the keys sent to it.
func installFakeTmuxQuietAgent(t *testing.T, pane string, panePID int) (sentKeys func() string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell stub")
	}
	dir := t.TempDir()
	paneFile, keyLog := filepath.Join(dir, "pane"), filepath.Join(dir, "keys")
	if err := os.WriteFile(paneFile, []byte(pane), 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour).Unix()
	script := fmt.Sprintf(`#!/bin/sh
case "$*" in
*send-keys*) echo "$*" >> %q ;;
*capture-pane*) cat %q ;;
*show-environment*) exit 1 ;;
*session_created*|*window_activity*) echo %d ;;
*pane_current_command*) echo claude ;;
*pane_pid*) echo %d ;;
esac
`, keyLog, paneFile, old, panePID)
	if err := os.WriteFile(filepath.Join(dir, "tmux"), []byte(script), 0o755); err != nil { //nolint:gosec // G306: test stub must be executable
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return func() string {
		data, _ := os.ReadFile(keyLog)
		return string(data)
	}
}

func onePolecatTown(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	for _, dir := range []string{"mayor", "testrig/polecats/scavenger"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "mayor", "town.json"), []byte(`{"name":"test"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	return root
}

// A PID no process can have, so the fake pane has no descendants.
const noSuchPID = 99999999

func TestDetectStalledPolecats_NoKeystrokesReportsOnly(t *testing.T) {
	keys := installFakeTmuxQuietAgent(t, fakeTrustDialog, noSuchPID)

	res := DetectStalledPolecatsWithOptions(onePolecatTown(t), "testrig", DetectStalledOptions{NoKeystrokes: true})

	if got := keys(); got != "" {
		t.Errorf("keys sent under report-only: %q", got)
	}
	if len(res.Stalled) != 1 || res.Stalled[0].Action != "detected-keys-withheld" {
		t.Errorf("stalled = %+v, want one detected-keys-withheld", res.Stalled)
	}
}

func TestDetectStalledPolecats_DismissesVisibleDialog(t *testing.T) {
	keys := installFakeTmuxQuietAgent(t, fakeTrustDialog, noSuchPID)

	res := DetectStalledPolecats(onePolecatTown(t), "testrig")

	if keys() == "" || len(res.Stalled) != 1 || res.Stalled[0].Action != "auto-dismissed" {
		t.Errorf("keys = %q, stalled = %+v, want the dialog dismissed", keys(), res.Stalled)
	}
}

// "auto-dismissed" must mean keys were sent.
func TestDetectStalledPolecats_NoDialogIsNotReportedDismissed(t *testing.T) {
	keys := installFakeTmuxQuietAgent(t, "❯ \n", noSuchPID)

	res := DetectStalledPolecats(onePolecatTown(t), "testrig")

	if got := keys(); got != "" {
		t.Errorf("keys sent with no dialog: %q", got)
	}
	if len(res.Stalled) != 1 || res.Stalled[0].Action != "no-dialog (no keys sent)" {
		t.Errorf("stalled = %+v, want one with no keys sent", res.Stalled)
	}
}

// stalledWithHeartbeat runs stall detection on a quiet session, created an hour
// ago, whose heartbeat was written sinceCreation later with the given context.
func stalledWithHeartbeat(t *testing.T, sinceCreation time.Duration, context string) (string, []StalledResult) {
	t.Helper()
	keys := installFakeTmuxQuietAgent(t, fakeTrustDialog, noSuchPID)
	root := onePolecatTown(t)
	initRegistryFromTownRoot(root)
	name := session.PolecatSessionName(session.PrefixFor("testrig"), "scavenger")
	dir := filepath.Join(root, ".runtime", "heartbeats")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	stamp := time.Now().Add(-time.Hour + sinceCreation).UTC().Format(time.RFC3339)
	hb := fmt.Sprintf(`{"timestamp":%q,"state":"working","context":%q}`, stamp, context)
	if err := os.WriteFile(filepath.Join(dir, name+".json"), []byte(hb), 0o600); err != nil {
		t.Fatal(err)
	}

	res := DetectStalledPolecats(root, "testrig")
	return keys(), res.Stalled
}

// A heartbeat of the agent's own, written after the startup window, means it got
// past startup, however quiet its pane is now.
func TestDetectStalledPolecats_ActivityAfterStartupIsNotAStall(t *testing.T) {
	keys, stalled := stalledWithHeartbeat(t, 5*time.Minute, "")

	if keys != "" || len(stalled) != 0 {
		t.Errorf("keys = %q, stalled = %+v, want neither", keys, stalled)
	}
}

// A slow spawn writes its heartbeat long after creation even if the agent hung.
func TestDetectStalledPolecats_LateSpawnHeartbeatIsStillAStall(t *testing.T) {
	_, stalled := stalledWithHeartbeat(t, 200*time.Second, polecat.SpawnHeartbeatContext)

	if len(stalled) != 1 {
		t.Errorf("stalled = %+v, want one", stalled)
	}
}

func TestDetectStalledPolecats_RunningShellCommandIsNotAStall(t *testing.T) {
	// The test process stands in for the pane, with a child whose command line
	// looks like a Claude Code shell.
	cmd := exec.Command("sh", "-c", "sleep 30; :", "/shell-snapshots/snapshot-test")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	keys := installFakeTmuxQuietAgent(t, fakeTrustDialog, os.Getpid())

	res := DetectStalledPolecats(onePolecatTown(t), "testrig")

	if keys() != "" || len(res.Stalled) != 0 {
		t.Errorf("keys = %q, stalled = %+v, want neither", keys(), res.Stalled)
	}
}

// Not parallel: overrides package-level seams.
func TestDetectZombiePolecats_NoKeystrokesWithholdsNudge(t *testing.T) {
	keys := installFakeTmuxQuietAgent(t, "❯ \n", noSuchPID)
	stubRestartSeams(t, nil, nil)
	bd, _ := mockBd(
		func([]string) (string, error) {
			return `[{"agent_state":"working","description":"cleanup_status: clean\nactive_mr: gt-mr\nexit_type: COMPLETED\ncompletion_time: 2026-01-01T00:00:00Z"}]`, nil
		},
		func([]string) error { return nil },
	)

	res := DetectZombiePolecatsWithOptions(bd, onePolecatTown(t), "testrig", nil, DetectZombieOptions{NoRestart: true, NoKeystrokes: true})

	if got := keys(); got != "" {
		t.Errorf("keys sent under report-only: %q", got)
	}
	if len(res.Zombies) != 1 || !strings.HasPrefix(res.Zombies[0].Action, "nudge-withheld") {
		t.Errorf("zombies = %+v, want one with its nudge withheld", res.Zombies)
	}
}

// Clearing the metadata or creating a wisp under a hold would lose the nudges.
func TestDiscoverCompletions_NoKeystrokesLeavesCompletionForLaterScan(t *testing.T) {
	for name, mrLine := range map[string]string{"merge-ready": "mr_id: gt-mr\n", "idle": ""} {
		t.Run(name, func(t *testing.T) {
			keys := installFakeTmuxQuietAgent(t, "❯ \n", noSuchPID)
			var writes []string
			bd, _ := mockBd(
				func(args []string) (string, error) {
					switch args[0] {
					case "show":
						return `[{"description":"role_type: polecat\nexit_type: COMPLETED\n` + strings.ReplaceAll(mrLine, "\n", `\n`) + `branch: b\ncompletion_time: 2026-01-01T00:00:00Z"}]`, nil
					case "create":
						writes = append(writes, args[0])
						return `{"id":"gt-wisp"}`, nil
					}
					return "[]", nil
				},
				func(args []string) error {
					writes = append(writes, args[0])
					return nil
				},
			)

			res := DiscoverCompletionsWithOptions(bd, onePolecatTown(t), "testrig", nil, DiscoverCompletionsOptions{NoKeystrokes: true})

			if got := keys(); got != "" {
				t.Errorf("keys sent under report-only: %q", got)
			}
			if len(writes) != 0 {
				t.Errorf("bead writes under hold: %q", writes)
			}
			if len(res.Discovered) != 1 || res.Discovered[0].Error == nil || !strings.HasPrefix(res.Discovered[0].Action, "completion-withheld") {
				t.Errorf("discovered = %+v, want one withheld", res.Discovered)
			}
		})
	}
}
