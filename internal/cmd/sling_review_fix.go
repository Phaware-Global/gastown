package cmd

import (
	"errors"
	"fmt"
	"strings"

	"github.com/steveyegge/gastown/internal/beads"
	"github.com/steveyegge/gastown/internal/polecat"
	"github.com/steveyegge/gastown/internal/tmux"
)

// A review-fix puts a polecat on a branch another worker wrote, so its session
// must run the trusted git hooks. A session's environment is fixed when it
// starts, so a running polecat is stopped and started again.

// Seams for tests.
var (
	prepareReviewFixRestartFn = prepareReviewFixRestart
	stopPolecatForRestartFn   = stopPolecatForRestart
	unhookSlungBeadFn         = unhookSlungBead
	storeFieldsInBeadFn       = storeFieldsInBead
)

// isReviewFixSling reports whether a dispatch has the polecat work on an
// existing PR branch: --review-pr, --review-branch, --pr or --branch.
func isReviewFixSling(reviewPR int, reviewBranch, resumeBranch string) bool {
	return reviewPR > 0 || reviewBranch != "" || resumeBranch != ""
}

// prepareReviewFixRestart checks that the running polecat agentID can be
// restarted for beadID, without changing anything.
func prepareReviewFixRestart(townRoot, agentID, beadID string, force bool) (*SpawnedPolecatInfo, error) {
	parts := strings.Split(agentID, "/")
	rigName, name := parts[0], parts[2]
	_, r, err := getRig(rigName)
	if err != nil {
		return nil, err
	}
	if err := refuseBusyPolecat(beads.New(r.BeadsPath()), agentID, beadID, force); err != nil {
		return nil, err
	}
	return &SpawnedPolecatInfo{
		RigName:     rigName,
		PolecatName: name,
		SessionName: polecat.NewSessionManager(tmux.NewTmux(), r).SessionName(name),
		account:     slingAccount,
		agent:       slingAgent,
		reviewFix:   true,
	}, nil
}

// refuseBusyPolecat keeps a restart from discarding the session of a polecat
// that is working on something else.
func refuseBusyPolecat(l interface {
	List(beads.ListOptions) ([]*beads.Issue, error)
}, agentID, beadID string, force bool) error {
	if force {
		return nil
	}
	for _, status := range []string{beads.StatusHooked, "in_progress"} {
		issues, err := l.List(beads.ListOptions{Status: status, Assignee: agentID, Priority: -1})
		if err != nil {
			return fmt.Errorf("cannot tell whether %s is idle (use --force to restart it anyway): %w", agentID, err)
		}
		for _, issue := range issues {
			if issue.ID != beadID {
				return fmt.Errorf("%s is working on %s, which a restart would interrupt (use --force to restart it anyway)", agentID, issue.ID)
			}
		}
	}
	return nil
}

func stopPolecatForRestart(s *SpawnedPolecatInfo) error {
	townRoot, r, err := getRig(s.RigName)
	if err != nil {
		return err
	}
	err = polecat.NewSessionManager(tmux.NewTmux(), r).Stop(s.PolecatName, false)
	if err != nil && !errors.Is(err, polecat.ErrSessionNotFound) {
		return err
	}
	// A leftover heartbeat would describe the old session to the new one.
	polecat.RemoveSessionHeartbeat(townRoot, s.SessionName)
	return nil
}
