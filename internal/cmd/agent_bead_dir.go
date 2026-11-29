package cmd

import (
	"errors"
	"os"
	"strings"

	"github.com/steveyegge/gastown/internal/beads"
	"github.com/steveyegge/gastown/internal/workspace"
)

// errAgentBeadNotFound reports that a database does not hold an agent bead.
var errAgentBeadNotFound = errors.New("agent bead not found")

// bdReportsNoIssue reports whether bd output says the issue itself is absent.
// A bare "not found" is not enough: bd also says it of a missing database.
func bdReportsNoIssue(output string) bool {
	for _, phrase := range []string{"no issue found", "no issues found", "issue not found"} {
		if strings.Contains(output, phrase) {
			return true
		}
	}
	return false
}

// agentBeadsDir returns the beads directory to read and write agentBead in.
// Agent beads live in the town database, but some rigs keep theirs in the rig
// database. The town wins when both hold the ID. localDir is used only when the
// town definitely does not hold it, so an unreadable town fails the caller
// instead of diverting writes to a rig copy.
func agentBeadsDir(agentBead, localDir string) string {
	townRoot, err := workspace.FindFromCwd()
	if err != nil || townRoot == "" {
		return localDir
	}
	townDir := beads.ResolveBeadsDir(townRoot)
	if _, err := os.Stat(townDir); err != nil || townDir == localDir {
		return localDir
	}
	if _, err := getAllAgentLabels(agentBead, townDir); errors.Is(err, errAgentBeadNotFound) {
		return localDir
	}
	return townDir
}
