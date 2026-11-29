package cmd

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/steveyegge/gastown/internal/execution"
	"github.com/steveyegge/gastown/internal/witness"
)

type fakeSlots struct {
	slots execution.Slots
	err   error
}

func (f fakeSlots) Worker() string { return "worker:1" }
func (f fakeSlots) Slots(context.Context, string) (execution.Slots, error) {
	return f.slots, f.err
}

// Not parallel: overrides package-level seams.
func TestCheckPolecatRestart(t *testing.T) {
	oldHeld, oldSlots, oldQueued := polecatRestartHeld, polecatSlotReporter, queuedDispatches
	t.Cleanup(func() { polecatRestartHeld, polecatSlotReporter, queuedDispatches = oldHeld, oldSlots, oldQueued })

	remote := func(free int, holds bool) execution.SlotReporter {
		return fakeSlots{slots: execution.Slots{Free: free, Holds: holds}}
	}
	boom := errors.New("boom")
	for _, tt := range []struct {
		name      string
		held      bool
		heldErr   error
		remote    execution.SlotReporter
		queued    int
		queuedErr error
		wantErr   string // empty: allowed
	}{
		{name: "local"},
		{name: "on hold", held: true, wantErr: "restart hold"},
		{name: "hold unreadable", heldErr: boom, wantErr: "restart hold"},
		{name: "last slot, dispatch queued", remote: remote(1, false), queued: 1, wantErr: "last free"},
		{name: "last slot, nothing queued", remote: remote(1, false)},
		{name: "last slot, queue unreadable", remote: remote(1, false), queuedErr: boom, wantErr: "last free"},
		{name: "two slots, dispatch queued", remote: remote(2, false), queued: 1},
		{name: "no free slot", remote: remote(0, false), wantErr: "no free"},
		{name: "already holds its slot", remote: remote(0, true), queued: 1},
		{name: "unlimited", remote: remote(execution.UnlimitedSlots, false), queued: 1},
		{name: "worker unreachable", remote: fakeSlots{err: boom}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			polecatRestartHeld = func(_, _, _ string) (bool, error) { return tt.held, tt.heldErr }
			polecatSlotReporter = func(string) (execution.SlotReporter, error) { return tt.remote, nil }
			queuedDispatches = func(_, _ string) (int, error) { return tt.queued, tt.queuedErr }

			err := checkPolecatRestart(t.TempDir(), "rig", "toast")

			if tt.wantErr == "" && err != nil {
				t.Fatalf("refused: %v", err)
			}
			if tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)) {
				t.Fatalf("error = %v, want one containing %q", err, tt.wantErr)
			}
		})
	}
}

func TestCountActiveWorkZombiesSkipsHeld(t *testing.T) {
	result := &witness.DetectZombiePolecatsResult{Zombies: []witness.ZombieResult{
		{PolecatName: "a", WasActive: true},
		{PolecatName: "b", WasActive: true, Held: true},
	}}
	if got := countActiveWorkZombies(result); got != 1 {
		t.Errorf("count = %d, want 1: a held polecat must not be reported as died", got)
	}
}
