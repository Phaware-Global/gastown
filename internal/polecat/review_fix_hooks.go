package polecat

import (
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/steveyegge/gastown/internal/beads"
	"github.com/steveyegge/gastown/internal/githooks"
)

// ResumeBranchVar prefixes the formula var that records, on the bead, a
// dispatch onto an existing branch (gt sling --branch or --pr).
const ResumeBranchVar = "resume_branch="

type assignedLister interface {
	List(beads.ListOptions) ([]*beads.Issue, error)
}

// ReviewFixHooksEnv returns the git hooks environment of a session for the
// polecat assignee. A review-fix dispatch has the polecat check out another
// worker's PR branch, so it runs the trusted hooks in place of the checkout's;
// other polecats keep their hooks and get nil. dispatched is true when the
// caller already knows this is a review-fix. A failed lookup is treated as one,
// so that an unreadable bead cannot let PR-authored hooks run.
func ReviewFixHooksEnv(l assignedLister, townRoot, assignee, workDir string, dispatched bool) map[string]string {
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
	env := githooks.SessionEnv(townRoot)
	env["GT_POLECAT_PATH"] = workDir // the worktree the trusted pre-push guards
	return env
}

func holdsReviewFix(l assignedLister, assignee string) (bool, error) {
	for _, status := range []string{"open", "in_progress", beads.StatusHooked} {
		issues, err := l.List(beads.ListOptions{Status: status, Assignee: assignee, Priority: -1})
		if err != nil {
			return false, err
		}
		for _, issue := range issues {
			f := beads.ParseAttachmentFields(issue)
			if f == nil {
				continue
			}
			resumed := slices.ContainsFunc(f.AttachedVars, func(v string) bool { return strings.HasPrefix(v, ResumeBranchVar) })
			if f.ReviewPR > 0 || f.ReviewBranch != "" || resumed {
				return true, nil
			}
		}
	}
	return false, nil
}
