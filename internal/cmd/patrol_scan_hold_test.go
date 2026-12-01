package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/steveyegge/gastown/internal/mail"
	"github.com/steveyegge/gastown/internal/witness"
)

// Not parallel: overrides package-level seams and the working directory.
func TestPatrolScanHonorsZombieRestartHold(t *testing.T) {
	for _, held := range []bool{true, false} {
		root := t.TempDir()
		for _, dir := range []string{"mayor", "deacon"} {
			if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(root, "mayor", "town.json"), []byte(`{"name":"test"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if held {
			if err := os.WriteFile(filepath.Join(root, "deacon", "HOLD_ZOMBIE_RESTART"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		t.Chdir(root)

		var zombieOpts witness.DetectZombieOptions
		var stallOpts witness.DetectStalledOptions
		var completionOpts witness.DiscoverCompletionsOptions
		oldZ, oldS, oldC, oldRig := detectZombies, detectStalls, discoverCompletions, patrolScanRig
		t.Cleanup(func() { detectZombies, detectStalls, discoverCompletions, patrolScanRig = oldZ, oldS, oldC, oldRig })
		patrolScanRig = "testrig"
		detectZombies = func(_ *witness.BdCli, _, _ string, _ *mail.Router, o witness.DetectZombieOptions) *witness.DetectZombiePolecatsResult {
			zombieOpts = o
			return &witness.DetectZombiePolecatsResult{}
		}
		detectStalls = func(_, _ string, o witness.DetectStalledOptions) *witness.DetectStalledPolecatsResult {
			stallOpts = o
			return &witness.DetectStalledPolecatsResult{}
		}
		discoverCompletions = func(_ *witness.BdCli, _, _ string, _ *mail.Router, o witness.DiscoverCompletionsOptions) *witness.DiscoverCompletionsResult {
			completionOpts = o
			return &witness.DiscoverCompletionsResult{}
		}

		out := captureStdout(t, func() {
			if err := runPatrolScan(&cobra.Command{}, nil); err != nil {
				t.Fatal(err)
			}
		})

		if zombieOpts.NoRestart != held || zombieOpts.NoKeystrokes != held || stallOpts.NoKeystrokes != held || completionOpts.NoKeystrokes != held {
			t.Errorf("held=%v: zombies=%+v stalls=%+v completions=%+v", held, zombieOpts, stallOpts, completionOpts)
		}
		if got := strings.Contains(out, "HOLD_ZOMBIE_RESTART"); got != held {
			t.Errorf("held=%v: hold announced = %v, output:\n%s", held, got, out)
		}
	}
}

func TestQuietSenderSuppressesNotification(t *testing.T) {
	recorder := &zombieNotificationRecorder{}
	if err := (quietSender{recorder}).Send(&mail.Message{}); err != nil {
		t.Fatal(err)
	}
	if len(recorder.messages) != 1 || !recorder.messages[0].SuppressNotify {
		t.Errorf("messages = %+v, want one with notification suppressed", recorder.messages)
	}
}
