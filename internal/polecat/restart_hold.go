package polecat

import (
	"errors"
	"fmt"
	"path/filepath"

	"github.com/steveyegge/gastown/internal/beads"
	"github.com/steveyegge/gastown/internal/execution"
)

// RestartHeld reports whether the polecat's agent bead carries
// beads.LabelRestartHold. A polecat with no agent bead is not held; any other
// failure to read it is returned, and callers must not start the session.
func RestartHeld(townRoot, rigName, polecatName string) (bool, error) {
	id := beads.PolecatBeadIDWithPrefix(beads.GetPrefixForRig(townRoot, rigName), rigName, polecatName)
	issue, err := beads.New(filepath.Join(townRoot, rigName)).ForAgentBead().Show(id)
	if errors.Is(err, beads.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("reading agent bead %s: %w", id, err)
	}
	return beads.HasLabel(issue, beads.LabelRestartHold), nil
}

// SlotReporter returns the capacity reporter of the rig's remote worker, or nil
// for a local rig or a backend that does not limit sessions.
func SlotReporter(rigPath string) (execution.SlotReporter, error) {
	cfg := rigExecutionConfig(rigPath)
	if !cfg.IsRemote() {
		return nil, nil
	}
	backend, err := execution.ForConfig(cfg)
	if err != nil {
		return nil, err
	}
	reporter, _ := backend.(execution.SlotReporter)
	return reporter, nil
}
