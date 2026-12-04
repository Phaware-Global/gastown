package refinery

import (
	"errors"
	"fmt"
	"io"
	"path"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/steveyegge/gastown/internal/beads"
	"github.com/steveyegge/gastown/internal/git"
)

// An APPROVED review alone says little about which code was approved: GitHub
// keeps it active across later pushes, and a clean update-branch moves its
// commit_id to the new head. What an approval covers is therefore proven from
// our own record of what was up for approval: the head SHA, its own-diff
// fingerprint, the base branch, the merge base and the time, kept on the MR
// bead. The base branch is the MR's target only when the rig allows it (its
// default branch or one in merge_queue.allowed_targets), and never the PR's own
// base, which its author can change. An approval counts only if
//   - the PR's base is exactly that branch, which still contains the merge base
//     recorded at the handoff,
//   - it was submitted after that record,
//   - every later commit is an untouched merge from the base branch (its tree
//     is what git merges its parents to, so no hand-resolved conflict), and
//   - the commit the review names (its commit_id) is the head, or is on the
//     head's first-parent line with only untouched base merges after it, and
//     has the same own-diff fingerprint as the head.
// The last rule stops an approver on a stale page, who approves commit X after
// a re-handoff for Y, from covering Y, including when Y is a force-push of X's
// lines to other places.

// ApprovalHandoff is what is up for approval, and since when.
type ApprovalHandoff struct {
	SHA     string
	PatchID string
	Base    string // base branch name
	BaseSHA string // merge base of Base and SHA
	At      time.Time
	// Asked reports that the gate has asked the approver to review this record.
	Asked bool
}

// HandoffStore persists the ApprovalHandoff of a PR. Load returns nil, nil when
// none is recorded.
type HandoffStore interface {
	Load(prNumber int) (*ApprovalHandoff, error)
	Save(prNumber int, h ApprovalHandoff) error
}

// PRBaseMismatchError reports that a PR's base branch, or the target its MR
// names, is not the branch it may be merged into. No approval can fix it; the
// base or target has to be set back.
type PRBaseMismatchError struct {
	PRNumber int
	Recorded string // the branch the PR may merge into
	Current  string // the PR's base now
	MRTarget string // set instead of Current when the MR's target is not allowed
}

func (e *PRBaseMismatchError) Error() string {
	if e.MRTarget != "" {
		return fmt.Sprintf("PR #%d: its MR targets %q, which is neither the default branch %s nor in merge_queue.allowed_targets; "+
			"add it to the rig settings, or change the MR target and the PR base",
			e.PRNumber, e.MRTarget, e.Recorded)
	}
	return fmt.Sprintf("PR #%d targets %q, but it is to be merged into %s; set its base back to %s",
		e.PRNumber, e.Current, e.Recorded, e.Recorded)
}

// approvalCoverageProvider is the optional PRProvider surface the coverage gate
// needs. A provider without it cannot prove coverage, so the gate fails closed.
type approvalCoverageProvider interface {
	BaseBranch(prNumber int) (string, error)
	// Approvals maps each lower-cased login whose newest verdict is APPROVED
	// to that review's submission time and the commit it names.
	Approvals(prNumber int) (map[string]git.PRApproval, error)
}

// ApprovalCoverage checks that a PR's approvals cover the code about to merge.
type ApprovalCoverage struct {
	Provider PRProvider
	Git      *git.Git
	Store    HandoffStore
	// Approver and MinApprovals are the gates being enforced; with neither set
	// there is no approval to cover.
	Approver     string
	MinApprovals int
	// Target returns the branch the PR may merge into (see trustedTarget).
	// Without one nothing can be proven.
	Target func(prNumber int) (string, error)
	Out    io.Writer
	Now    func() time.Time // nil means time.Now
}

var fullSHAPattern = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)

type coverageState struct {
	head, patchID string
	branch        string // the expected target branch
	base          string // its remote-tracking ref
	mergeBase     string
}

// Check returns the verified head SHA when the configured approvals cover it,
// so the caller can pin the merge to that commit. With no gate configured it
// returns "", nil.
//
// A PR whose base is not the expected target is refused with a
// *PRBaseMismatchError, which waiting for approval cannot clear. Found before
// the comparison, it leaves nothing recorded or requested.
//
// This is the step that asks the approver for review, so callers run it only
// once the PR is ready for them. When there is no record, or the branch has
// moved past what it covers, Check records the current head, requests the
// approver and every reviewer whose approval that drops, and returns a
// *NeedsApprovalError: approvals submitted before the new record no longer
// count. When the record still covers the head but lacks the approver's
// approval and they have not been asked for it, Check asks them once.
func (c *ApprovalCoverage) Check(prNumber int) (string, error) {
	if c.Approver == "" && c.MinApprovals <= 0 {
		return "", nil
	}
	cp, ok := c.Provider.(approvalCoverageProvider)
	if !ok {
		return "", fmt.Errorf("PR provider cannot prove what PR #%d's approval covers: %w", prNumber, ErrUnsupported)
	}
	now := c.now()
	state, err := c.inspect(cp, prNumber)
	if err != nil {
		return "", err
	}
	record, err := c.Store.Load(prNumber)
	if err != nil {
		return "", fmt.Errorf("loading the approval handoff for PR #%d: %w", prNumber, err)
	}

	stale := "no record of what the approver was asked to review"
	if record != nil {
		if stale, err = c.checkRecord(prNumber, record, state); err != nil {
			return "", fmt.Errorf("comparing PR #%d with its approval handoff: %w", prNumber, err)
		}
	}
	if stale != "" {
		return "", c.rehandoff(cp, prNumber, state, now, stale)
	}

	approvals, err := cp.Approvals(prNumber)
	if err != nil {
		return "", fmt.Errorf("reading approvals on PR #%d: %w", prNumber, err)
	}
	covering := map[string]bool{}
	var uncovered []string
	for login, approval := range approvals {
		if !approval.At.After(record.At) {
			continue
		}
		covers, why := c.approvalCoversHead(approval, state)
		if covers {
			covering[login] = true
		} else {
			uncovered = append(uncovered, login+"'s approval "+why)
		}
	}
	sort.Strings(uncovered)
	note := ""
	if len(uncovered) > 0 {
		note = ": " + strings.Join(uncovered, "; ")
	}
	since := record.At.UTC().Format(time.RFC3339)
	if c.Approver != "" && !covering[strings.ToLower(c.Approver)] {
		asked, err := c.askApprover(prNumber, *record)
		if err != nil {
			return "", err
		}
		if asked != "" {
			note += "; " + asked
		}
		return "", &NeedsApprovalError{PRNumber: prNumber, Detail: fmt.Sprintf(
			"PR #%d requires an approving review from %s of head %s, submitted after the review handoff at %s%s",
			prNumber, c.Approver, shortSHA(state.head), since, note)}
	}
	if len(covering) < c.MinApprovals {
		return "", &NeedsApprovalError{PRNumber: prNumber, Detail: fmt.Sprintf(
			"PR #%d has %d of %d required approvals of head %s submitted after the review handoff at %s%s",
			prNumber, len(covering), c.MinApprovals, shortSHA(state.head), since, note)}
	}
	// The merge pins only the head, so look at the base again last.
	if err := checkPRBase(cp, prNumber, state.branch); err != nil {
		return "", err
	}
	return state.head, nil
}

// CheckBase returns a *PRBaseMismatchError when the PR is aimed at a branch it
// may not merge into, and records and requests nothing. Callers run it before
// the approval gate, so that such a PR is not reported as awaiting approval.
// With no gate, or a provider Check will refuse anyway, it returns nil.
func (c *ApprovalCoverage) CheckBase(prNumber int) error {
	cp, ok := c.Provider.(approvalCoverageProvider)
	if !ok || (c.Approver == "" && c.MinApprovals <= 0) {
		return nil
	}
	want, err := c.target(prNumber)
	if err != nil {
		return err
	}
	return checkPRBase(cp, prNumber, want)
}

// Merge merges the PR at head, as returned by Check. Under a gate it reads the
// PR's base once more immediately before the merge call. The merge API pins the
// head but takes no expected base, so a retarget between that read and the call
// is not caught.
func (c *ApprovalCoverage) Merge(prNumber int, method, head string) (string, error) {
	if head != "" {
		if err := c.CheckBase(prNumber); err != nil {
			return "", err
		}
	}
	return MergeAtHead(c.Provider, prNumber, method, head)
}

func (c *ApprovalCoverage) target(prNumber int) (string, error) {
	if c.Target == nil {
		return "", fmt.Errorf("PR #%d has no expected target branch to check its base against", prNumber)
	}
	want, err := c.Target(prNumber)
	if err != nil {
		return "", fmt.Errorf("finding the target branch of PR #%d: %w", prNumber, err)
	}
	if want == "" {
		return "", fmt.Errorf("PR #%d has an empty expected target branch", prNumber)
	}
	return want, nil
}

// checkRecord is staleReason for a loaded record. A record with a head,
// fingerprint and time but neither base field was written before the base was
// recorded. Its base is filled in from the PR's current target and kept, with
// its time, if the record then still covers the PR, so approvals given against
// it keep counting.
func (c *ApprovalCoverage) checkRecord(prNumber int, record *ApprovalHandoff, s coverageState) (string, error) {
	if record.Base != "" || record.BaseSHA != "" || !fullSHAPattern.MatchString(record.SHA) {
		return c.staleReason(record, s)
	}
	has, err := c.Git.HasCommit(record.SHA)
	if err != nil {
		return "", err
	}
	if !has {
		return fmt.Sprintf("the handed-off commit %s is no longer available", shortSHA(record.SHA)), nil
	}
	filled := *record
	filled.Base = s.branch
	if filled.BaseSHA, err = c.Git.MergeBase(s.base, record.SHA); err != nil {
		return "", err
	}
	stale, err := c.staleReason(&filled, s)
	if err != nil || stale != "" {
		return stale, err
	}
	if err := c.Store.Save(prNumber, filled); err != nil {
		return "", fmt.Errorf("adding the base to the approval handoff for PR #%d: %w", prNumber, err)
	}
	*record = filled
	return "", nil
}

// approvalCoversHead reports whether an approval submitted after the handoff
// is of the code being merged. An approval of the head itself is. An approval of
// another commit X is only if X is on head's first-parent line and everything
// after it is an untouched merge of the base branch: the same rule the handoff
// record is held to. The own-diff fingerprint is then an extra check, not the
// proof, because it ignores where a hunk sits and so cannot tell a force-push
// that relocates lines from the commit that was reviewed. Otherwise it returns
// why, naming commits by short SHA only. A commit that cannot be inspected does
// not cover.
func (c *ApprovalCoverage) approvalCoversHead(a git.PRApproval, s coverageState) (bool, string) {
	id := strings.ToLower(a.CommitID)
	if id == s.head {
		return true, ""
	}
	if !fullSHAPattern.MatchString(id) {
		return false, "names no usable commit"
	}
	if err := c.Git.EnsureCommit("origin", id); err != nil {
		return false, fmt.Sprintf("names commit %s, which could not be fetched", shortSHA(id))
	}
	descends, err := c.Git.IsFirstParentAncestor(id, s.head)
	if err != nil {
		return false, fmt.Sprintf("names commit %s, whose place in head %s's history could not be inspected", shortSHA(id), shortSHA(s.head))
	}
	if !descends {
		return false, fmt.Sprintf("names commit %s, which head %s does not build on", shortSHA(id), shortSHA(s.head))
	}
	commits, err := c.Git.CommitsNotCleanlyMergedFromBase(id, s.head, s.base)
	if err != nil {
		return false, fmt.Sprintf("names commit %s, whose later commits could not be inspected", shortSHA(id))
	}
	if len(commits) > 0 {
		return false, fmt.Sprintf("names commit %s, after which commits other than clean merges of the base branch were pushed: %s",
			shortSHA(id), strings.Join(commits, ", "))
	}
	patchID, err := c.Git.OwnDiffID(s.base, id)
	if err != nil {
		return false, fmt.Sprintf("names commit %s, which could not be inspected", shortSHA(id))
	}
	if patchID != s.patchID {
		return false, fmt.Sprintf("names commit %s, whose own diff differs from head %s", shortSHA(id), shortSHA(s.head))
	}
	return true, ""
}

// askApprover requests the approver's review of a covering record unless that
// was already done, and returns what happened. The record is marked before
// asking so a failed request is not repeated on every poll.
func (c *ApprovalCoverage) askApprover(prNumber int, record ApprovalHandoff) (string, error) {
	if record.Asked {
		return "", nil
	}
	record.Asked = true
	if err := c.Store.Save(prNumber, record); err != nil {
		return "", fmt.Errorf("marking the approval handoff for PR #%d as requested: %w", prNumber, err)
	}
	if err := c.Provider.RequestReview(prNumber, []string{c.Approver}); err != nil {
		return fmt.Sprintf("requesting %s FAILED (%v); request the review by hand", c.Approver, err), nil
	}
	return "requested review from " + c.Approver, nil
}

// RecordHandoff records the current head as what is up for approval, without
// asking the approver to review it; Check does that. A record that still covers
// the head is kept, so approvals already given against it stay valid. Writing a
// new one drops earlier approvals, so those reviewers, the approver included,
// are asked again.
func (c *ApprovalCoverage) RecordHandoff(prNumber int) error {
	cp, ok := c.Provider.(approvalCoverageProvider)
	if !ok {
		return fmt.Errorf("PR provider cannot record an approval handoff for PR #%d: %w", prNumber, ErrUnsupported)
	}
	now := c.now()
	state, err := c.inspect(cp, prNumber)
	if err != nil {
		return err
	}
	record, err := c.Store.Load(prNumber)
	if err != nil {
		return fmt.Errorf("loading the approval handoff for PR #%d: %w", prNumber, err)
	}
	if record != nil {
		stale, err := c.checkRecord(prNumber, record, state)
		if err != nil {
			return err
		}
		if stale == "" {
			return nil
		}
	}
	dropped, err := droppedApprovers(cp, prNumber, now)
	if err != nil {
		return err
	}
	if err := c.Store.Save(prNumber, state.handoff(now)); err != nil {
		return err
	}
	if action := c.rerequest(prNumber, dropped); action != "" && c.Out != nil {
		_, _ = fmt.Fprintf(c.Out, "[Engineer] PR #%d: new approval handoff; %s\n", prNumber, action)
	}
	return nil
}

func (s coverageState) handoff(at time.Time) ApprovalHandoff {
	return ApprovalHandoff{SHA: s.head, PatchID: s.patchID, Base: s.branch, BaseSHA: s.mergeBase, At: at}
}

// droppedApprovers lists the reviewers whose approvals a record written at now
// stops counting.
func droppedApprovers(cp approvalCoverageProvider, prNumber int, now time.Time) ([]string, error) {
	approvals, err := cp.Approvals(prNumber)
	if err != nil {
		return nil, fmt.Errorf("reading approvals on PR #%d: %w", prNumber, err)
	}
	var logins []string
	for login, approval := range approvals {
		if !approval.At.After(now) {
			logins = append(logins, login)
		}
	}
	sort.Strings(logins)
	return logins, nil
}

// withApprover returns the configured approver followed by the other logins.
func (c *ApprovalCoverage) withApprover(logins []string) []string {
	if c.Approver == "" {
		return logins
	}
	users := []string{c.Approver}
	for _, login := range logins {
		if !strings.EqualFold(login, c.Approver) {
			users = append(users, login)
		}
	}
	return users
}

// rerequest asks users to review, one at a time so that one GitHub rejects does
// not lose the others. It returns what happened, or "" when there is nobody to
// ask.
func (c *ApprovalCoverage) rerequest(prNumber int, users []string) string {
	var asked, failed []string
	for _, user := range users {
		if err := c.Provider.RequestReview(prNumber, []string{user}); err != nil {
			failed = append(failed, fmt.Sprintf("re-requesting %s FAILED (%v); request the review by hand", user, err))
		} else {
			asked = append(asked, user)
		}
	}
	if len(asked) > 0 {
		failed = append([]string{"re-requested review from " + strings.Join(asked, ", ")}, failed...)
	}
	return strings.Join(failed, "; ")
}

func (c *ApprovalCoverage) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func (c *ApprovalCoverage) inspect(cp approvalCoverageProvider, prNumber int) (coverageState, error) {
	var s coverageState
	var err error
	if s.branch, err = c.target(prNumber); err != nil {
		return s, err
	}
	if s.head, err = c.Provider.CurrentHeadSHA(prNumber); err != nil {
		return s, fmt.Errorf("reading PR #%d head: %w", prNumber, err)
	}
	if !fullSHAPattern.MatchString(s.head) {
		return s, fmt.Errorf("PR #%d has no usable head (%q)", prNumber, s.head)
	}
	if err := checkPRBase(cp, prNumber, s.branch); err != nil {
		return s, err
	}
	if err := c.Git.FetchPRForCoverage("origin", s.branch, prNumber); err != nil {
		return s, fmt.Errorf("fetching PR #%d and its base: %w", prNumber, err)
	}
	s.base = "refs/remotes/origin/" + s.branch
	if s.mergeBase, err = c.Git.MergeBase(s.base, s.head); err != nil {
		return s, fmt.Errorf("finding the merge base of PR #%d: %w", prNumber, err)
	}
	if s.patchID, err = c.Git.OwnDiffID(s.base, s.head); err != nil {
		return s, fmt.Errorf("computing PR #%d own-diff patch-id: %w", prNumber, err)
	}
	return s, nil
}

// checkPRBase returns a *PRBaseMismatchError unless the PR's base branch is
// exactly want.
func checkPRBase(cp approvalCoverageProvider, prNumber int, want string) error {
	prBase, err := cp.BaseBranch(prNumber)
	if err != nil {
		return fmt.Errorf("reading PR #%d base branch: %w", prNumber, err)
	}
	if prBase != want {
		return &PRBaseMismatchError{PRNumber: prNumber, Recorded: want, Current: prBase}
	}
	return nil
}

// staleReason says why record no longer covers s, or "" when it does.
func (c *ApprovalCoverage) staleReason(record *ApprovalHandoff, s coverageState) (string, error) {
	if !fullSHAPattern.MatchString(record.SHA) {
		return fmt.Sprintf("the recorded handoff SHA %q is not a commit ID", record.SHA), nil
	}
	if record.Base != s.branch {
		return fmt.Sprintf("the handoff was recorded against base %s, not %s", record.Base, s.branch), nil
	}
	if !fullSHAPattern.MatchString(record.BaseSHA) {
		return fmt.Sprintf("the recorded merge base %q is not a commit ID", record.BaseSHA), nil
	}
	if record.SHA != s.head {
		descends, err := c.Git.IsFirstParentAncestor(record.SHA, s.head)
		if err != nil {
			return "", err
		}
		if !descends {
			return fmt.Sprintf("the branch was rewritten: head %s no longer builds on the handed-off %s",
				shortSHA(s.head), shortSHA(record.SHA)), nil
		}
		commits, err := c.Git.CommitsNotCleanlyMergedFromBase(record.SHA, s.head, s.base)
		if err != nil {
			return "", err
		}
		if len(commits) > 0 {
			return fmt.Sprintf("commits other than clean merges of the base branch were pushed after the handoff at %s: %s",
				shortSHA(record.SHA), strings.Join(commits, ", ")), nil
		}
	}
	// The base may only have moved forward since the handoff. A recorded commit
	// that is gone (the base was rewritten and pruned) cannot show that.
	has, err := c.Git.HasCommit(record.BaseSHA)
	if err != nil {
		return "", err
	}
	if !has {
		return fmt.Sprintf("the base recorded at the handoff, %s, is no longer available", shortSHA(record.BaseSHA)), nil
	}
	forward, err := c.Git.IsAncestor(record.BaseSHA, s.base)
	if err != nil {
		return "", err
	}
	if !forward {
		return fmt.Sprintf("base %s no longer contains %s, the base recorded at the handoff",
			s.branch, shortSHA(record.BaseSHA)), nil
	}
	if record.PatchID != s.patchID {
		return fmt.Sprintf("the PR's own diff changed between the handoff at %s and head %s",
			shortSHA(record.SHA), shortSHA(s.head)), nil
	}
	return "", nil
}

// rehandoff records the current head and requests the reviews, returning the
// refusal. The record is saved before asking so a failed request is not repeated
// on every poll; the refusal says when it must be requested by hand.
func (c *ApprovalCoverage) rehandoff(cp approvalCoverageProvider, prNumber int, s coverageState, now time.Time, reason string) error {
	// Read first: failing here leaves no record, so the next poll retries.
	dropped, err := droppedApprovers(cp, prNumber, now)
	if err != nil {
		return err
	}
	record := s.handoff(now)
	record.Asked = c.Approver != ""
	if err := c.Store.Save(prNumber, record); err != nil {
		return fmt.Errorf("PR #%d approval is not proven (%s), and recording a new handoff failed: %w", prNumber, reason, err)
	}
	action := c.rerequest(prNumber, c.withApprover(dropped))
	if action == "" {
		action = "a new approval is required"
	}
	detail := fmt.Sprintf("PR #%d approval does not cover head %s: %s; %s", prNumber, shortSHA(s.head), reason, action)
	if c.Out != nil {
		_, _ = fmt.Fprintf(c.Out, "[Engineer] %s\n", detail)
	}
	return &NeedsApprovalError{PRNumber: prNumber, Detail: detail}
}

// MergeAtHead merges the PR, pinned to head when the provider can pin it so a
// push that lands after the coverage check is refused rather than merged.
func MergeAtHead(provider PRProvider, prNumber int, method, head string) (string, error) {
	if pinned, ok := provider.(interface {
		MergePRAtHead(prNumber int, method, head string) (string, error)
	}); ok && head != "" {
		return pinned.MergePRAtHead(prNumber, method, head)
	}
	return provider.MergePR(prNumber, method)
}

// mrHandoffStore keeps the handoff in the MR bead's fields.
type mrHandoffStore struct {
	beads *beads.Beads
	mrID  string // empty: look the MR up by PR number
}

// NewMRHandoffStore returns the HandoffStore backed by the MR bead mrID, or by
// the live MR tracking the PR when mrID is empty.
func NewMRHandoffStore(bd *beads.Beads, mrID string) HandoffStore {
	return &mrHandoffStore{beads: bd, mrID: mrID}
}

func (s *mrHandoffStore) resolve(prNumber int) (string, error) {
	if s.mrID != "" {
		return s.mrID, nil
	}
	mr, err := s.beads.FindMRForReviewPR(prNumber)
	if err != nil {
		return "", err
	}
	if mr == nil {
		return "", errors.New("no live MR bead tracks this PR, so there is nowhere to record what was approved")
	}
	return mr.ID, nil
}

// MRTarget returns the Target of a PR tracked by the MR bead mrID, or by the
// live MR tracking the PR when mrID is empty. See trustedTarget.
func MRTarget(bd *beads.Beads, mrID, defaultBranch string, allowed []string) func(prNumber int) (string, error) {
	return mrTarget(bd.FindMRForReviewPR, bd.Show, mrID, defaultBranch, allowed)
}

// mrTarget is MRTarget with its bead access injected.
func mrTarget(findMR func(prNumber int) (*beads.Issue, error), show BeadShower, mrID, defaultBranch string, allowed []string) func(prNumber int) (string, error) {
	return func(prNumber int) (string, error) {
		var issue *beads.Issue
		var err error
		if mrID != "" {
			issue, err = show(mrID)
		} else {
			issue, err = findMR(prNumber)
		}
		if err != nil {
			return "", err
		}
		fields := beads.ParseMRFields(issue)
		if fields == nil {
			return defaultBranch, nil
		}
		if fields.ReviewPR != 0 && fields.ReviewPR != prNumber {
			return "", fmt.Errorf("MR %s tracks PR #%d, not #%d", issue.ID, fields.ReviewPR, prNumber)
		}
		return trustedTarget(prNumber, fields.Target, defaultBranch, allowed)
	}
}

// trustedTarget returns the branch a gated PR must be based on. The MR's target
// is written by the worker whose PR is being gated, so it only chooses among
// the branches the rig allows: its default branch and those matching an allowed
// path.Match glob ("*" does not cross "/"). An MR naming no target means the
// default branch; one naming any other branch is refused, as is a branch that
// only a malformed glob would match.
func trustedTarget(prNumber int, mrTargetField, defaultBranch string, allowed []string) (string, error) {
	if mrTargetField == "" || mrTargetField == defaultBranch {
		return defaultBranch, nil
	}
	if slices.ContainsFunc(allowed, func(pattern string) bool {
		ok, err := path.Match(pattern, mrTargetField)
		return err == nil && ok
	}) {
		return mrTargetField, nil
	}
	return "", &PRBaseMismatchError{PRNumber: prNumber, Recorded: defaultBranch, MRTarget: mrTargetField}
}

func (s *mrHandoffStore) show(id string, prNumber int) (*beads.Issue, *beads.MRFields, error) {
	issue, err := s.beads.Show(id)
	if err != nil {
		return nil, nil, err
	}
	fields := beads.ParseMRFields(issue)
	if fields == nil {
		fields = &beads.MRFields{}
	}
	if fields.ReviewPR != 0 && fields.ReviewPR != prNumber {
		return nil, nil, fmt.Errorf("MR %s tracks PR #%d, not #%d", id, fields.ReviewPR, prNumber)
	}
	return issue, fields, nil
}

func (s *mrHandoffStore) Load(prNumber int) (*ApprovalHandoff, error) {
	id, err := s.resolve(prNumber)
	if err != nil {
		return nil, err
	}
	_, fields, err := s.show(id, prNumber)
	if err != nil {
		return nil, err
	}
	return handoffFromFields(fields), nil
}

// handoffFromFields returns the record kept in fields, or nil when it is absent
// or partial, which is treated as never handed off. Both base fields empty is
// an older record rather than a partial one; checkRecord completes it.
func handoffFromFields(fields *beads.MRFields) *ApprovalHandoff {
	at, err := time.Parse(time.RFC3339, fields.ApprovalHandoffAt)
	if err != nil || fields.ApprovalHandoffSHA == "" || fields.ApprovalHandoffPatchID == "" ||
		(fields.ApprovalHandoffBase == "") != (fields.ApprovalHandoffBaseSHA == "") {
		return nil
	}
	return &ApprovalHandoff{
		SHA: fields.ApprovalHandoffSHA, PatchID: fields.ApprovalHandoffPatchID,
		Base: fields.ApprovalHandoffBase, BaseSHA: fields.ApprovalHandoffBaseSHA, At: at,
		Asked: fields.ApprovalHandoffAsked == "true",
	}
}

func (s *mrHandoffStore) Save(prNumber int, h ApprovalHandoff) error {
	id, err := s.resolve(prNumber)
	if err != nil {
		return err
	}
	unlock, err := s.beads.LockBead(id)
	if err != nil {
		return fmt.Errorf("acquiring bead lock: %w", err)
	}
	defer unlock()
	issue, fields, err := s.show(id, prNumber)
	if err != nil {
		return err
	}
	fields.ApprovalHandoffSHA = h.SHA
	fields.ApprovalHandoffPatchID = h.PatchID
	fields.ApprovalHandoffBase = h.Base
	fields.ApprovalHandoffBaseSHA = h.BaseSHA
	fields.ApprovalHandoffAt = h.At.UTC().Format(time.RFC3339)
	fields.ApprovalHandoffAsked = ""
	if h.Asked {
		fields.ApprovalHandoffAsked = "true"
	}
	desc := beads.SetMRFields(issue, fields)
	return s.beads.Update(id, beads.UpdateOptions{Description: &desc})
}
