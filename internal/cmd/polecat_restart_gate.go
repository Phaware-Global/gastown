package cmd

import (
	"context"
	"fmt"
	"path/filepath"
	"time"

	"github.com/steveyegge/gastown/internal/beads"
	"github.com/steveyegge/gastown/internal/execution"
	"github.com/steveyegge/gastown/internal/polecat"
	"github.com/steveyegge/gastown/internal/session"
	"github.com/steveyegge/gastown/internal/witness"
)

// Seams for tests.
var (
	polecatRestartHeld  = polecat.RestartHeld
	polecatSlotReporter = polecat.SlotReporter
	queuedDispatches    = countQueuedDispatches
	polecatAssignedWork = witness.HasAssignedWork
)

// slotQueryTimeout bounds the capacity question put to a remote worker.
const slotQueryTimeout = 15 * time.Second

// checkPolecatRestart is the gate every command that starts or restarts an
// existing polecat's session passes before touching it. It refuses a polecat on
// restart hold, and a remote one that would take a slot its worker lacks, or
// its last free slot while dispatches are queued and it has no hooked or
// in_progress bead. Dispatch does not pass here.
func checkPolecatRestart(townRoot, rigName, polecatName string) error {
	address := rigName + "/" + polecatName
	held, err := polecatRestartHeld(townRoot, rigName, polecatName)
	if err != nil {
		return fmt.Errorf("not starting %s: cannot tell whether it is on restart hold: %w", address, err)
	}
	if held {
		return fmt.Errorf("not starting %s: it is on restart hold; remove the %q label from its agent bead to lift it", address, beads.LabelRestartHold)
	}

	reporter, err := polecatSlotReporter(filepath.Join(townRoot, rigName))
	if err != nil || reporter == nil {
		return nil // local, or a configuration the session start itself reports
	}
	ctx, cancel := context.WithTimeout(context.Background(), slotQueryTimeout)
	defer cancel()
	slots, err := reporter.Slots(ctx, session.PolecatSessionName(session.PrefixFor(rigName), polecatName))
	if err != nil {
		return nil // an unreachable worker fails the start itself, taking no slot
	}
	switch {
	case slots.Holds || slots.Free == execution.UnlimitedSlots || slots.Free > 1:
		return nil
	case slots.Free == 0:
		return fmt.Errorf("not starting %s: worker %s has no free session slot", address, reporter.Worker())
	}
	// The last slot. Work already assigned does not yield to new dispatch.
	if assigned, err := polecatAssignedWork(townRoot, rigName, polecatName); err == nil && assigned {
		return nil
	}
	queued, err := queuedDispatches(townRoot, reporter.Worker())
	if err != nil {
		return fmt.Errorf("not starting %s: would take the last free slot on %s and the dispatch queue cannot be read: %w", address, reporter.Worker(), err)
	}
	if queued > 0 {
		return fmt.Errorf("not starting %s: would take the last free slot on %s with %d dispatch(es) queued", address, reporter.Worker(), queued)
	}
	return nil
}

// countQueuedDispatches counts the scheduled beads ready to dispatch to a rig
// that runs on the given worker.
func countQueuedDispatches(townRoot, worker string) (int, error) {
	pending, err := getReadySlingContexts(townRoot)
	if err != nil {
		return 0, err
	}
	count := 0
	for _, b := range pending {
		reporter, err := polecatSlotReporter(filepath.Join(townRoot, b.TargetRig))
		if err != nil {
			return 0, err
		}
		if reporter != nil && reporter.Worker() == worker {
			count++
		}
	}
	return count, nil
}
