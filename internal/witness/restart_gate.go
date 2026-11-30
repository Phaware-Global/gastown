package witness

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/steveyegge/gastown/internal/beads"
	"github.com/steveyegge/gastown/internal/git"
	"github.com/steveyegge/gastown/internal/tmux"
	"github.com/steveyegge/gastown/internal/util"
)

// listAssignedWork returns the beads assigned to assignee in the given status,
// from both the rig and the town databases. Hooked wisps are included.
// A var so tests can supply the hook contents.
var listAssignedWork = func(townRoot, rigName, assignee, status string) ([]*beads.Issue, error) {
	rigDir := beads.GetRigDirForName(townRoot, rigName)
	if rigDir == "" {
		rigDir = filepath.Join(townRoot, rigName)
	}
	var found []*beads.Issue
	for _, dir := range []string{rigDir, townRoot} {
		issues, err := beads.New(dir).List(beads.ListOptions{Status: status, Assignee: assignee, Priority: -1})
		if err != nil {
			return nil, fmt.Errorf("listing %s work for %s in %s: %w", status, assignee, dir, err)
		}
		found = append(found, issues...)
	}
	return found, nil
}

// HasAssignedWork reports whether a bead is hooked or in progress under the
// polecat's name.
func HasAssignedWork(townRoot, rigName, polecatName string) (bool, error) {
	assignee := rigName + "/polecats/" + polecatName
	for _, status := range []string{beads.StatusHooked, "in_progress"} {
		issues, err := listAssignedWork(townRoot, rigName, assignee, status)
		if err != nil {
			return false, err
		}
		if len(issues) > 0 {
			return true, nil
		}
	}
	return false, nil
}

// stopPolecatSession kills a polecat's session, keeping its worktree and branch.
// On a remote rig the worktree is on the worker, where the witness cannot see
// whether it holds unsaved work, so the worker session is always kept.
// A var so tests can observe whether a stop was attempted.
var stopPolecatSession = func(workDir, rigName, polecatName string) error {
	address := fmt.Sprintf("%s/%s", rigName, polecatName)
	if err := util.ExecRun(workDir, "gt", "session", "stop", address, "--force", "--keep-worker"); err != nil {
		return fmt.Errorf("session stop failed: %w", err)
	}
	return nil
}

// setPolecatIdle records agent_state=idle on a polecat's agent bead.
// A var so tests can observe the write.
var setPolecatIdle = func(workDir, townRoot, rigName, polecatName string) error {
	agentBeadID := beads.PolecatBeadIDWithPrefix(beads.GetPrefixForRig(townRoot, rigName), rigName, polecatName)
	return beads.New(workDir).UpdateAgentState(agentBeadID, string(AgentStateIdle))
}

// stopTargetReplaced is the guard against stopping a session that was created
// after the zombie was detected. A var so tests can simulate that race.
var stopTargetReplaced = sessionRecreated

// retireIdlePolecat marks a polecat with no work as idle and drops its
// done-intent labels, so later patrols do not evaluate it again. A failed write
// leaves both in place and the next patrol retries.
func retireIdlePolecat(bd *BdCli, workDir, townRoot, rigName, polecatName string, snap *agentBeadSnapshot) {
	if err := setPolecatIdle(workDir, townRoot, rigName, polecatName); err != nil {
		fmt.Fprintf(os.Stderr, "witness: marking %s/%s idle: %v\n", rigName, polecatName, err)
		return
	}
	if snap == nil {
		return
	}
	var intents []string
	for _, e := range parseDoneIntentLabels(snap.Labels) {
		intents = append(intents, e.label)
	}
	if len(intents) > 0 {
		agentBeadID := beads.PolecatBeadIDWithPrefix(beads.GetPrefixForRig(townRoot, rigName), rigName, polecatName)
		clearDoneIntentLabels(bd, workDir, agentBeadID, intents)
	}
}

// polecatHasWork reports whether a polecat has a bead for a session to resume:
// on its hook, or hooked or in progress under its name. Changes left in the
// worktree are not work to resume; a session without a bead only occupies a
// slot. A lookup that fails counts as work, so it never strands a polecat.
func polecatHasWork(bd *BdCli, workDir, townRoot, rigName, polecatName, hookBead string) bool {
	if hookBead != "" {
		status, ok := getBeadStatus(bd, workDir, hookBead)
		if !ok || isOpenHookStatus(status) {
			return true
		}
	}
	assigned, err := HasAssignedWork(townRoot, rigName, polecatName)
	return assigned || err != nil
}

// unsavedWorkNote names, in a zombie's Action, work that no restart will pick up.
const unsavedWorkNote = "worktree holds unpushed or uncommitted changes"

// leaveDeadPolecatStopped settles a dead session whose polecat has no work. One
// with unsaved changes in its worktree is reported and keeps its agent state,
// so nothing takes it for a free polecat; any other is marked idle.
func leaveDeadPolecatStopped(bd *BdCli, workDir, townRoot, rigName, polecatName, sessionName string, t *tmux.Tmux, detectedAt time.Time, snap *agentBeadSnapshot, class ZombieClassification, opts DetectZombieOptions) (ZombieResult, bool) {
	if !hasUnsavedWork(townRoot, rigName, polecatName) {
		if !opts.NoRestart && !sessionRecreated(t, sessionName, detectedAt) {
			retireIdlePolecat(bd, workDir, townRoot, rigName, polecatName, snap)
		}
		return ZombieResult{}, false
	}
	zombie := ZombieResult{
		PolecatName:    polecatName,
		Classification: class,
		CleanupStatus:  snap.cleanupStatus(),
		Action:         "not-restarted (no hooked or in_progress bead; " + unsavedWorkNote + ")",
	}
	if snap != nil {
		zombie.AgentState = snap.AgentState
	}
	return zombie, true
}

// hasUnsavedWork reports whether the polecat's worktree holds uncommitted files,
// stashes or unpushed commits.
func hasUnsavedWork(townRoot, rigName, polecatName string) bool {
	clone := filepath.Join(townRoot, rigName, "polecats", polecatName, rigName)
	if _, err := os.Stat(clone); errors.Is(err, fs.ErrNotExist) {
		clone = filepath.Dir(clone)
	}
	// Without its own .git, git would answer for an enclosing repository.
	if _, err := os.Stat(filepath.Join(clone, ".git")); err != nil {
		return !errors.Is(err, fs.ErrNotExist)
	}
	status, err := git.NewGit(clone).CheckUncommittedWork()
	if err != nil {
		return true
	}
	return !status.CleanExcludingRuntime() || status.StashCount > 0 || status.UnpushedCommits > 0
}

// restartOrStop handles a zombie whose session is still up: restart it if the
// polecat has work for a new session, otherwise stop it.
func restartOrStop(bd *BdCli, workDir, townRoot, rigName, polecatName, sessionName string, t *tmux.Tmux, detectedAt time.Time, snap *agentBeadSnapshot, zombie *ZombieResult, opts DetectZombieOptions) {
	if opts.NoRestart {
		zombie.Action = restartSuppressedAction(zombie.Classification)
		return
	}
	if polecatHasWork(bd, workDir, townRoot, rigName, polecatName, zombie.HookBead) {
		if err := restartPolecatSession(workDir, rigName, polecatName); err != nil {
			zombie.Error = err
			zombie.Action = fmt.Sprintf("restart-failed (%s): %v", zombie.Classification, err)
		}
		return
	}
	// Not active work: there is nothing to report as lost or to re-dispatch.
	zombie.WasActive = false
	// The work check takes seconds, long enough for a sling to start a new
	// session under the same name.
	if stopTargetReplaced(t, sessionName, detectedAt) {
		zombie.Action = "stop-skipped (session recreated)"
		return
	}
	unsaved := hasUnsavedWork(townRoot, rigName, polecatName)
	zombie.Action = "stopped-session (no hooked or in_progress bead)"
	if unsaved {
		zombie.Action = "stopped-session (no hooked or in_progress bead; " + unsavedWorkNote + ")"
	}
	if err := stopPolecatSession(workDir, rigName, polecatName); err != nil {
		zombie.Error = err
		zombie.Action = fmt.Sprintf("stop-failed (%s): %v", zombie.Classification, err)
		return
	}
	if !unsaved {
		retireIdlePolecat(bd, workDir, townRoot, rigName, polecatName, snap)
	}
}
