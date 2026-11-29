package cmd

import (
	"fmt"
	"slices"
	"strings"

	"github.com/steveyegge/gastown/internal/beads"
	"github.com/steveyegge/gastown/internal/constants"
	"github.com/steveyegge/gastown/internal/git"
)

// reviewFixPublish is a remote review-fix polecat's work bound for the branch
// of the PR under review. That branch need not be the polecat's own, and the
// worker cannot push to it, so gt done publishes there from the host.
type reviewFixPublish struct {
	branch string // the PR's head branch
	head   string // the PR's head commit
	tip    string // the work commit to publish
}

// planReviewFixPublish decides where the work for PR prNumber goes. The branch
// is the one GitHub reports for the PR: the bead names the PR, and a
// review_branch it records can only cause a refusal, never pick the target.
func planReviewFixPublish(g *git.Git, w doneWork, prNumber int, reviewBranch, defaultBranch string, lookup func(int) (git.PRHead, error)) (reviewFixPublish, error) {
	var plan reviewFixPublish
	tip, err := g.Rev(w.rev)
	if err != nil {
		return plan, fmt.Errorf("resolving %s: %w", w.rev, err)
	}
	pr, err := lookup(prNumber)
	if err != nil {
		return plan, fmt.Errorf("reading PR #%d: %w", prNumber, err)
	}
	switch {
	case pr.CrossRepository:
		return plan, fmt.Errorf("PR #%d's branch is in another repository", prNumber)
	case pr.Branch == defaultBranch || git.IsProtectedBranch(pr.Branch):
		return plan, fmt.Errorf("PR #%d's branch %s is protected", prNumber, pr.Branch)
	case reviewBranch != "" && reviewBranch != pr.Branch:
		return plan, fmt.Errorf("PR #%d's branch is %s, but the bead's review_branch is %s", prNumber, pr.Branch, reviewBranch)
	case pr.SHA != tip && pr.State != "OPEN":
		return plan, fmt.Errorf("PR #%d is %s, not open", prNumber, pr.State)
	}
	return reviewFixPublish{branch: pr.Branch, head: pr.SHA, tip: tip}, nil
}

// remoteReviewFixPlan returns where to publish the work when issueID is a
// review-fix dispatch, and nil when it is not. The dispatch must be assigned to
// the polecat completing it, so that --issue cannot borrow another's PR.
func remoteReviewFixPlan(g *git.Git, w doneWork, cwd, rigName, polecat, issueID, defaultBranch string) (*reviewFixPublish, error) {
	issue, err := beads.NewWithBeadsDir(cwd, beads.ResolveBeadsDir(cwd)).Show(issueID)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", issueID, err)
	}
	fields := beads.ParseAttachmentFields(issue)
	if !isReviewFixDispatch(fields) {
		return nil, nil
	}
	if assignee, err := polecatNameFromAssignee(rigName, issue.Assignee); err != nil || assignee != polecat {
		return nil, fmt.Errorf("%s is assigned to %q, not to polecat %s", issueID, issue.Assignee, polecat)
	}
	plan, err := planReviewFixPublish(g, w, fields.ReviewPR, fields.ReviewBranch, defaultBranch, g.GhPrHead)
	if err != nil {
		return nil, err
	}
	return &plan, nil
}

// push fast-forwards the PR branch to the work. It does nothing when the PR
// head already is the work.
func (p reviewFixPublish) push(g *git.Git) error {
	if p.head == p.tip {
		return nil
	}
	// The host may not have the PR's head commit yet.
	if err := g.FetchBranch("origin", p.branch); err != nil {
		return fmt.Errorf("fetching %s: %w", p.branch, err)
	}
	return g.PublishFastForward(p.branch, p.head, p.tip, "origin")
}

// isOwnWorkBranch reports whether branch is in polecat name's namespace: the
// forms the proxy lets it push to under constants.RemoteWorkRefPrefix.
func isOwnWorkBranch(branch, name string) bool {
	if rest, ok := strings.CutPrefix(branch, constants.BranchPolecatPrefix+name+"/"); ok {
		return rest != "" && !strings.Contains(rest, "/")
	}
	stamp, ok := strings.CutPrefix(branch, constants.BranchPolecatPrefix+name+"-")
	return ok && branchTimestampPattern.MatchString(stamp)
}

// selectRemoteWorkBranch picks, from the branches that have a work ref, the one
// holding the polecat's current work: the one named for its issue, else the
// bead's review branch, else, for a review fix, the only one there is. Only the
// polecat's own namespace is considered, and anything ambiguous is refused.
func selectRemoteWorkBranch(workBranches []string, polecat, issueID, reviewBranch string, reviewFix bool) (string, error) {
	var own, forIssue []string
	for _, b := range workBranches {
		if !isOwnWorkBranch(b, polecat) {
			continue
		}
		own = append(own, b)
		if issueID != "" && parseBranchName(b).Issue == issueID {
			forIssue = append(forIssue, b)
		}
	}
	switch {
	case len(own) == 0:
		return "", fmt.Errorf("no work has been pushed to %s for polecat %s", constants.RemoteWorkRefPrefix, polecat)
	case len(forIssue) == 1:
		return forIssue[0], nil
	case len(forIssue) > 1:
		return "", fmt.Errorf("more than one work ref is named for %s: %s", issueID, strings.Join(forIssue, ", "))
	case slices.Contains(own, reviewBranch):
		return reviewBranch, nil
	case reviewFix && len(own) == 1:
		return own[0], nil
	}
	return "", fmt.Errorf("none of the work refs can be matched to issue %q: %s", issueID, strings.Join(own, ", "))
}

// detachedRemoteBranch names the branch of a remote polecat whose host worktree
// has none checked out, from its work refs and its bead.
func detachedRemoteBranch(g *git.Git, cwd, rigName, polecat string) (string, error) {
	workBranches, err := g.RemoteWorkBranches()
	if err != nil {
		return "", fmt.Errorf("listing work refs: %w", err)
	}
	issueID := doneIssue
	if issueID == "" {
		issueID, _ = selectAssignedIssue("", findAssignedBeadsForAgent(cwd, rigName+"/polecats/"+polecat))
	}
	var fields *beads.AttachmentFields
	if issueID != "" {
		issue, err := beads.New(cwd).Show(issueID)
		if err != nil {
			return "", fmt.Errorf("reading %s: %w", issueID, err)
		}
		fields = beads.ParseAttachmentFields(issue)
	}
	reviewBranch := ""
	if fields != nil {
		reviewBranch = fields.ReviewBranch
	}
	return selectRemoteWorkBranch(workBranches, polecat, issueID, reviewBranch, isReviewFixDispatch(fields))
}
