package cmd

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/steveyegge/gastown/internal/config"
	"github.com/steveyegge/gastown/internal/execution"
	"github.com/steveyegge/gastown/internal/polecat"
)

// heldBackend is a worker holding one session until it is released.
type heldBackend struct {
	execution.Backend
	releases int
}

func (b *heldBackend) Discover(context.Context, execution.IdentityTags) ([]execution.Endpoint, error) {
	return []execution.Endpoint{{ID: "w1"}}, nil
}

func (b *heldBackend) Release(context.Context, execution.Endpoint) error {
	b.releases++
	return nil
}

func TestSessionStop_KeepWorkerDoesNotReleaseTheWorkerSession(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not installed")
	}
	backend := &heldBackend{}
	execution.Register("heldtest", func(*config.ExecutionConfig) (execution.Backend, error) {
		return backend, nil
	})

	town := t.TempDir()
	rigPath := filepath.Join(town, "keeprig")
	for _, dir := range []string{filepath.Join(town, "mayor"), filepath.Join(rigPath, "settings")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(town, "mayor", "town.json"), []byte(`{"name":"t"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	rigs := &config.RigsConfig{Version: 1, Rigs: map[string]config.RigEntry{"keeprig": {}}}
	if err := config.SaveRigsConfig(filepath.Join(town, "mayor", "rigs.json"), rigs); err != nil {
		t.Fatal(err)
	}
	settings := config.NewRigSettings()
	settings.Execution = &config.ExecutionConfig{Backend: "heldtest"}
	if err := config.SaveRigSettings(config.RigSettingsPath(rigPath), settings); err != nil {
		t.Fatal(err)
	}
	t.Chdir(town)
	t.Cleanup(func() { sessionKeepWorker = false })

	sessionKeepWorker = true
	err := runSessionStop(sessionStopCmd, []string{"keeprig/gtkeepworkercat"})
	if !errors.Is(err, polecat.ErrSessionNotFound) {
		t.Errorf("stop --keep-worker = %v, want ErrSessionNotFound", err)
	}
	if backend.releases != 0 {
		t.Errorf("stop --keep-worker released the worker session")
	}

	sessionKeepWorker = false
	if err := runSessionStop(sessionStopCmd, []string{"keeprig/gtkeepworkercat"}); err != nil {
		t.Fatalf("stop: %v", err)
	}
	if backend.releases != 1 {
		t.Errorf("releases = %d, want 1", backend.releases)
	}
}

func TestStopSummary(t *testing.T) {
	for res, want := range map[polecat.StopResult]string{
		{HostStopped: true}:              "Session stopped.",
		{HostStopped: true, Released: 1}: "Session stopped. Worker sessions released: 1.",
		{Released: 2}:                    "No host session. Worker sessions released: 2.",
	} {
		if got := stopSummary(res); got != want {
			t.Errorf("stopSummary(%+v) = %q, want %q", res, got, want)
		}
	}
}
