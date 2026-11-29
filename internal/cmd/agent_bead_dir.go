package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"

	"github.com/steveyegge/gastown/internal/beads"
	"github.com/steveyegge/gastown/internal/style"
	"github.com/steveyegge/gastown/internal/workspace"
)

// agentBeadsDir returns the beads directory to read and write agentBead in.
// Agent beads live in the town database, but some rigs keep theirs in the rig
// database. The town wins when it holds an open copy of the ID, the rule the
// patrol formulas' lookup uses. It is an error for the town to be unreadable,
// so that writes are never diverted to a rig copy on a guess.
func agentBeadsDir(agentBead, localDir string) (string, error) {
	townRoot, err := workspace.FindFromCwd()
	if err != nil || townRoot == "" {
		return localDir, nil
	}
	townDir := beads.ResolveBeadsDir(townRoot)
	if _, err := os.Stat(townDir); err != nil || townDir == localDir {
		return localDir, nil
	}
	held, err := hasOpenBead(agentBead, townDir)
	if err != nil {
		return "", fmt.Errorf("reading town database for agent bead %s: %w", agentBead, err)
	}
	if !held {
		return localDir, nil
	}
	return townDir, nil
}

// hasOpenBead reports whether beadsDir's own database lists id as open.
//
// It uses bd list, not bd show: list succeeds with an empty result for an
// absent ID and fails when the database cannot be read, while show prints the
// same "no issues found" result for both, returns closed issues, and follows
// ID prefixes into other databases.
func hasOpenBead(id, beadsDir string) (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), bdCallTimeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, "bd", "list", "--id="+id, "--include-infra", "--limit=0", "--json") //nolint:gosec // G204: bd is a trusted internal tool
	cmd.Env = beads.BuildReadOnlyPinnedBDEnv(os.Environ(), beadsDir)
	cmd.WaitDelay = bdWaitDelay

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := beads.TrimWaitDelay(cmd.Run()); err != nil {
		if errMsg := beads.RedirectDoltStartHint(strings.TrimSpace(stderr.String())); errMsg != "" {
			return false, fmt.Errorf("%s", errMsg)
		}
		return false, err
	}
	var issues []json.RawMessage
	if err := json.Unmarshal(stdout.Bytes(), &issues); err != nil {
		return false, fmt.Errorf("parsing bd list output: %w", err)
	}
	return len(issues) > 0, nil
}

// heartbeatIfResolvable records liveness for an await command that could not
// choose a database before waiting. Only the heartbeat is written: the other
// state was never read.
func heartbeatIfResolvable(agentBead, localDir string, quiet bool) {
	beadsDir, err := agentBeadsDir(agentBead, localDir)
	if err == nil {
		err = updateAgentHeartbeat(agentBead, beadsDir)
	}
	if err != nil && !quiet {
		fmt.Printf("%s Failed to update agent heartbeat: %v\n", style.Dim.Render("⚠"), err)
	}
}
