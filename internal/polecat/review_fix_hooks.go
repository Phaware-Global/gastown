package polecat

import (
	"fmt"
	"os"

	"github.com/steveyegge/gastown/internal/beads"
	"github.com/steveyegge/gastown/internal/githooks"
)

type assignedLister interface {
	List(beads.ListOptions) ([]*beads.Issue, error)
}

// ReviewFixHooksEnv returns the git hooks environment of a session for the
// polecat assignee. A review-fix dispatch has the polecat check out another
// worker's PR branch, so it runs the trusted hooks in place of the checkout's;
// other polecats keep their hooks and get nil. dispatched is true when the
// caller already knows this is a review-fix. A failed lookup is treated as one,
// so that an unreadable bead cannot let PR-authored hooks run.
func ReviewFixHooksEnv(l assignedLister, townRoot, assignee string, dispatched bool) map[string]string {
	if !dispatched {
		var err error
		dispatched, err = holdsReviewFix(l, assignee)
		if err != nil {
			fmt.Fprintf(os.Stderr, "warning: cannot tell whether %s holds a review-fix, using the trusted git hooks: %v\n", assignee, err)
			dispatched = true
		}
	}
	if !dispatched {
		return nil
	}
	return githooks.SessionEnv(townRoot)
}

func holdsReviewFix(l assignedLister, assignee string) (bool, error) {
	for _, status := range []string{"open", "in_progress", beads.StatusHooked} {
		issues, err := l.List(beads.ListOptions{Status: status, Assignee: assignee, Priority: -1})
		if err != nil {
			return false, err
		}
		for _, issue := range issues {
			if f := beads.ParseAttachmentFields(issue); f != nil && (f.ReviewPR > 0 || f.ReviewBranch != "") {
				return true, nil
			}
		}
	}
	return false, nil
}
