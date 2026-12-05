package polecat

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/steveyegge/gastown/internal/config"
	"github.com/steveyegge/gastown/internal/execution"
	"github.com/steveyegge/gastown/internal/rig"
	"github.com/steveyegge/gastown/internal/tmux"
)

// slotBackend is a worker holding one session per polecat in held.
type slotBackend struct {
	tearDownBackend
	held        map[string]bool
	releaseErr  error
	busy        int    // how many releases answer ErrBusy first
	endsItself  bool   // the session is gone by the time Release arrives
	onProvision func() // runs inside Start, before its pane exists
}

func (b *slotBackend) Provision(_ context.Context, spec execution.PolecatSpec) (execution.Endpoint, error) {
	b.held[spec.Polecat] = true
	if b.onProvision != nil {
		b.onProvision()
	}
	return execution.Endpoint{ID: spec.Polecat}, nil
}

func (b *slotBackend) WrapCommand(execution.Endpoint, []string, map[string]string) ([]string, error) {
	return []string{"sleep", "60"}, nil
}

func (b *slotBackend) Discover(_ context.Context, f execution.IdentityTags) ([]execution.Endpoint, error) {
	if f.Rig != "myr" || !b.held[f.Polecat] {
		return nil, nil
	}
	return []execution.Endpoint{{ID: f.Polecat}}, nil
}

func (b *slotBackend) Release(_ context.Context, ep execution.Endpoint) error {
	if b.busy > 0 {
		b.busy--
		return execution.ErrBusy
	}
	if b.endsItself {
		delete(b.held, ep.ID)
		return errors.New("no such session on the worker")
	}
	if b.releaseErr != nil {
		return b.releaseErr
	}
	delete(b.held, ep.ID)
	return nil
}

// Teardown would destroy unsaved work: no stop path may call it.
func (b *slotBackend) Teardown(context.Context, execution.Endpoint) error {
	return errors.New("teardown called")
}

var slots = &slotBackend{}

func init() {
	execution.Register("slottest", func(*config.ExecutionConfig) (execution.Backend, error) {
		return slots, nil
	})
}

// remoteSlotManager returns a manager for a rig on slottest whose worker holds
// a session for slotcat, with no host tmux session.
func remoteSlotManager(t *testing.T) *SessionManager {
	t.Helper()
	rigPath := filepath.Join(t.TempDir(), "myr")
	settings := config.NewRigSettings()
	settings.Execution = &config.ExecutionConfig{Backend: "slottest"}
	if err := os.MkdirAll(filepath.Join(rigPath, "settings"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := config.SaveRigSettings(config.RigSettingsPath(rigPath), settings); err != nil {
		t.Fatal(err)
	}
	*slots = slotBackend{held: map[string]bool{"slotcat": true, "other": true}}
	return NewSessionManager(tmux.NewTmuxWithSocket(fmt.Sprintf("gt-test-release-%d", os.Getpid())), &rig.Rig{Name: "myr", Path: rigPath})
}

// A session whose host pane already died still holds its worker slot.
func TestStopAndRelease_DeadHostSessionFreesTheSlot(t *testing.T) {
	requireTmux(t)
	m := remoteSlotManager(t)

	res, err := m.StopAndRelease("slotcat", false)
	if err != nil {
		t.Fatalf("StopAndRelease: %v", err)
	}
	if res != (StopResult{Released: 1}) {
		t.Errorf("result = %+v, want one release and no host stop", res)
	}
	if slots.held["slotcat"] || !slots.held["other"] {
		t.Errorf("held = %v, want only other", slots.held)
	}
	// Nothing left to stop or release.
	if _, err := m.StopAndRelease("slotcat", false); !errors.Is(err, ErrSessionNotFound) || !strings.Contains(err.Error(), "worker lists none") {
		t.Errorf("second StopAndRelease = %v, want ErrSessionNotFound saying the worker lists none", err)
	}
}

func TestStopAndRelease_RunningSessionFreesTheSlot(t *testing.T) {
	requireTmux(t)
	m := remoteSlotManager(t)
	tm := m.tmux
	name := m.SessionName("slotcat")
	if err := tm.NewSessionWithCommand(name, t.TempDir(), "sleep 60"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tm.KillServer() })

	if res, err := m.StopAndRelease("slotcat", true); err != nil || res != (StopResult{HostStopped: true, Released: 1}) {
		t.Fatalf("StopAndRelease = %+v, %v, want the host stopped and one release", res, err)
	}
	if running, _ := tm.HasSession(name); running {
		t.Error("host session still running")
	}
	if slots.held["slotcat"] {
		t.Error("worker slot not released")
	}
}

func TestStopAndRelease_WorkerFailureIsReported(t *testing.T) {
	requireTmux(t)
	m := remoteSlotManager(t)
	slots.releaseErr = errors.New("worker unreachable")

	_, err := m.StopAndRelease("slotcat", false)
	if !errors.Is(err, slots.releaseErr) {
		t.Fatalf("StopAndRelease = %v, want the release error", err)
	}
}

func TestStopAndRelease_KeepsUnsavedWork(t *testing.T) {
	requireTmux(t)
	m := remoteSlotManager(t)
	slots.releaseErr = execution.ErrUnsavedWork

	_, err := m.StopAndRelease("slotcat", false)
	if !errors.Is(err, execution.ErrUnsavedWork) || !slots.held["slotcat"] {
		t.Fatalf("StopAndRelease = %v, held = %v, want the session kept", err, slots.held)
	}
}

// The agent takes a moment to exit after its pane is stopped.
func TestStopAndRelease_WaitsForTheAgentToExit(t *testing.T) {
	requireTmux(t)
	m := remoteSlotManager(t)
	slots.busy = 1

	if _, err := m.StopAndRelease("slotcat", false); err != nil || slots.held["slotcat"] {
		t.Fatalf("StopAndRelease = %v, held = %v, want released", err, slots.held)
	}
}

// Stop alone keeps the worker session: restart reattaches to it.
func TestStop_KeepsTheWorkerSession(t *testing.T) {
	requireTmux(t)
	m := remoteSlotManager(t)

	_ = m.Stop("slotcat", true)
	if !slots.held["slotcat"] {
		t.Error("Stop released the worker session")
	}
}

func TestStopAndRelease_SessionEndedBeforeTeardownCountsAsReleased(t *testing.T) {
	requireTmux(t)
	m := remoteSlotManager(t)
	slots.endsItself = true

	if _, err := m.StopAndRelease("slotcat", false); err != nil {
		t.Fatalf("StopAndRelease = %v, want nil", err)
	}
}

// A stop that arrives while Start is provisioning must wait for the pane, not
// release the session that the pane is about to attach to.
func TestStopAndRelease_WaitsForAConcurrentStart(t *testing.T) {
	requireTmux(t)
	m := remoteSlotManager(t)
	delete(slots.held, "slotcat")
	if err := os.MkdirAll(filepath.Join(m.rig.Path, "polecats", "slotcat"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.tmux.KillServer() })

	stopped := make(chan error, 1)
	slots.onProvision = func() {
		go func() {
			_, err := m.StopAndRelease("slotcat", true)
			stopped <- err
		}()
		select {
		case err := <-stopped:
			t.Errorf("StopAndRelease returned %v while Start was provisioning", err)
			stopped <- err
		case <-time.After(time.Second):
		}
	}

	// Start's own result depends on how far it got before the stop.
	_ = m.Start("slotcat", SessionStartOptions{})
	if err := <-stopped; err != nil {
		t.Fatalf("StopAndRelease: %v", err)
	}
	if running, _ := m.tmux.HasSession(m.SessionName("slotcat")); running {
		t.Error("host session left running without its worker session")
	}
}

// A pane under the session's name belongs to a later Start, which is attached
// to the worker session, so a failed Start must not release it.
func TestTeardownFailedStart(t *testing.T) {
	requireTmux(t)
	m := remoteSlotManager(t)
	prov := &remoteProvision{backend: slots, ep: execution.Endpoint{ID: "slotcat"}}
	name := m.SessionName("slotcat")
	if err := m.tmux.NewSessionWithCommand(name, t.TempDir(), "sleep 60"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.tmux.KillServer() })

	m.teardownFailedStart(prov, "slotcat", name)
	if !slots.held["slotcat"] {
		t.Error("released a session that has a pane")
	}
	if err := m.tmux.KillSession(name); err != nil {
		t.Fatal(err)
	}
	m.teardownFailedStart(prov, "slotcat", name)
	if slots.held["slotcat"] {
		t.Error("worker slot not released")
	}
}
