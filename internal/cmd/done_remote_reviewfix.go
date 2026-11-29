package cmd

import (
	"fmt"
	"slices"
	"strings"
	"time"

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

// planReviewFixPublish decides whether the work may go to the branch gt sling
// dispatched. GitHub must report the PR open with that branch as its head.
func planReviewFixPublish(g *git.Git, w doneWork, rec reviewDispatch, defaultBranch string, lookup func(int) (git.PRHead, error)) (reviewFixPublish, error) {
	var plan reviewFixPublish
	tip, err := g.Rev(w.rev)
	if err != nil {
		return plan, fmt.Errorf("resolving %s: %w", w.rev, err)
	}
	pr, err := lookup(rec.PR)
	if err != nil {
		return plan, fmt.Errorf("reading PR #%d: %w", rec.PR, err)
	}
	switch {
	case pr.State != "OPEN":
		return plan, fmt.Errorf("PR #%d is %s, not open", rec.PR, pr.State)
	case pr.CrossRepository:
		return plan, fmt.Errorf("PR #%d's branch is in another repository", rec.PR)
	case pr.Branch != rec.Branch:
		return plan, fmt.Errorf("PR #%d's branch is %s, but %s was dispatched", rec.PR, pr.Branch, rec.Branch)
	case pr.Branch == defaultBranch || git.IsProtectedBranch(pr.Branch):
		return plan, fmt.Errorf("PR #%d's branch %s is protected", rec.PR, pr.Branch)
	case pr.SHA != rec.Head && pr.SHA != tip:
		return plan, fmt.Errorf("PR #%d's head moved from %s to %s since the dispatch; dispatch it again", rec.PR, rec.Head, pr.SHA)
	}
	return reviewFixPublish{branch: pr.Branch, head: pr.SHA, tip: tip}, nil
}

// deliveredReviewFix returns the open or merged PR a review-fix bead names when
// its head already is the work, as on a retry after publishing. The bead's PR
// number is safe to use here: nothing is pushed on the strength of it.
func deliveredReviewFix(g *git.Git, w doneWork, cwd, issueID string) *git.PRHead {
	issue, err := beads.NewWithBeadsDir(cwd, beads.ResolveBeadsDir(cwd)).Show(issueID)
	if err != nil {
		return nil // planning reads it again and reports the failure
	}
	fields := beads.ParseAttachmentFields(issue)
	if !isReviewFixDispatch(fields) {
		return nil
	}
	tip, tipErr := g.Rev(w.rev)
	pr, err := g.GhPrHead(fields.ReviewPR)
	if tipErr != nil || err != nil || pr.SHA != tip || (pr.State != "OPEN" && pr.State != "MERGED") {
		return nil
	}
	return &pr
}

// remoteReviewFixPlan returns where to publish the work when issueID is a
// review-fix dispatch, and nil when it is not. The push target comes from the
// record gt sling wrote for this polecat. The bead, which the agent can edit,
// never picks it: a bead that disagrees with the record is refused.
func remoteReviewFixPlan(g *git.Git, w doneWork, townRoot, cwd, rigName, polecat, issueID, defaultBranch string) (*reviewFixPublish, error) {
	issue, err := beads.NewWithBeadsDir(cwd, beads.ResolveBeadsDir(cwd)).Show(issueID)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", issueID, err)
	}
	rec, err := readReviewDispatch(townRoot, rigName, polecat)
	if err != nil {
		return nil, err
	}
	fields := beads.ParseAttachmentFields(issue)
	claimed := isReviewFixDispatch(fields)
	switch {
	case rec == nil || rec.Bead != issueID:
		if !claimed {
			return nil, nil
		}
		return nil, fmt.Errorf("%s names PR #%d, but gt sling recorded no review-fix dispatch of it to %s; dispatch it with gt sling --review-pr and --review-branch", issueID, fields.ReviewPR, polecat)
	case !claimed || fields.ReviewPR != rec.PR:
		return nil, fmt.Errorf("%s no longer names PR #%d from its dispatch record", issueID, rec.PR)
	}
	if age := time.Since(rec.Issued); age > reviewDispatchTTL {
		return nil, fmt.Errorf("the dispatch of %s expired after %s; dispatch it again", issueID, reviewDispatchTTL)
	}
	if assignee, err := polecatNameFromAssignee(rigName, issue.Assignee); err != nil || assignee != polecat {
		return nil, fmt.Errorf("%s is assigned to %q, not to polecat %s", issueID, issue.Assignee, polecat)
	}
	plan, err := planReviewFixPublish(g, w, *rec, defaultBranch, g.GhPrHead)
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
// has none checked out, from its work refs and its dispatch.
func detachedRemoteBranch(g *git.Git, townRoot, cwd, rigName, polecat string) (string, error) {
	workBranches, err := g.RemoteWorkBranches()
	if err != nil {
		return "", fmt.Errorf("listing work refs: %w", err)
	}
	issueID := doneIssue
	if issueID == "" {
		issueID, _ = selectAssignedIssue("", findAssignedBeadsForAgent(cwd, rigName+"/polecats/"+polecat))
	}
	rec, err := readReviewDispatch(townRoot, rigName, polecat)
	if err != nil {
		return "", err
	}
	if rec != nil && rec.Bead == issueID {
		return selectRemoteWorkBranch(workBranches, polecat, issueID, rec.Branch, true)
	}
	// A consumed record leaves only the bead to pick among the polecat's own
	// refs for a retry; it still publishes nothing without a record.
	if issue, err := beads.NewWithBeadsDir(cwd, beads.ResolveBeadsDir(cwd)).Show(issueID); err == nil {
		if fields := beads.ParseAttachmentFields(issue); isReviewFixDispatch(fields) {
			return selectRemoteWorkBranch(workBranches, polecat, issueID, fields.ReviewBranch, true)
		}
	}
	return selectRemoteWorkBranch(workBranches, polecat, issueID, "", false)
}
