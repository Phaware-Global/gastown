package refinery

import (
	"errors"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/steveyegge/gastown/internal/beads"
	"github.com/steveyegge/gastown/internal/git"
)

// An APPROVED review alone says little about which code was approved: GitHub
// keeps it active across later pushes, and a clean update-branch moves its
// commit_id to the new head. What an approval covers is therefore proven from
// our own record of what the approver was handed: the head SHA, its own-diff
// fingerprint and the time, kept on the MR bead. An approval counts only if
//   - it was submitted after that record,
//   - every later commit is an untouched merge from the base branch (its tree
//     is what git merges its parents to, so no hand-resolved conflict), and
//   - the commit the review names (its commit_id) is the head, or is on the
//     head's first-parent line with only untouched base merges after it, and
//     has the same own-diff fingerprint as the head.
// The last rule stops an approver on a stale page, who approves commit X after
// a re-handoff for Y, from covering Y, including when Y is a force-push of X's
// lines to other places.

// ApprovalHandoff is what the approver was asked to review, and when.
type ApprovalHandoff struct {
	SHA     string
	PatchID string
	At      time.Time
}

// HandoffStore persists the ApprovalHandoff of a PR. Load returns nil, nil when
// none is recorded.
type HandoffStore interface {
	Load(prNumber int) (*ApprovalHandoff, error)
	Save(prNumber int, h ApprovalHandoff) error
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
	Out          io.Writer
	Now          func() time.Time // nil means time.Now
}

var fullSHAPattern = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)

type coverageState struct {
	head, base, patchID string
}

// Check returns the verified head SHA when the configured approvals cover it,
// so the caller can pin the merge to that commit. With no gate configured it
// returns "", nil.
//
// When there is no record, or the branch has moved past what it covers, Check
// records the current head, re-requests the approver and returns a
// *NeedsApprovalError: approvals submitted before the new record no longer
// count.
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
		if stale, err = c.staleReason(record, state); err != nil {
			return "", fmt.Errorf("comparing PR #%d with its approval handoff: %w", prNumber, err)
		}
	}
	if stale != "" {
		return "", c.rehandoff(prNumber, state, now, stale)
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
		return "", &NeedsApprovalError{PRNumber: prNumber, Detail: fmt.Sprintf(
			"PR #%d requires an approving review from %s of head %s, submitted after the review handoff at %s%s",
			prNumber, c.Approver, shortSHA(state.head), since, note)}
	}
	if len(covering) < c.MinApprovals {
		return "", &NeedsApprovalError{PRNumber: prNumber, Detail: fmt.Sprintf(
			"PR #%d has %d of %d required approvals of head %s submitted after the review handoff at %s%s",
			prNumber, len(covering), c.MinApprovals, shortSHA(state.head), since, note)}
	}
	return state.head, nil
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

// RecordHandoff records the current head as what the approver is being asked to
// review. A record that still covers the head is kept, so approvals already
// given against it stay valid.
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
		stale, err := c.staleReason(record, state)
		if err != nil {
			return err
		}
		if stale == "" {
			return nil
		}
	}
	return c.Store.Save(prNumber, ApprovalHandoff{SHA: state.head, PatchID: state.patchID, At: now})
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
	if s.head, err = c.Provider.CurrentHeadSHA(prNumber); err != nil {
		return s, fmt.Errorf("reading PR #%d head: %w", prNumber, err)
	}
	branch, err := cp.BaseBranch(prNumber)
	if err != nil {
		return s, fmt.Errorf("reading PR #%d base branch: %w", prNumber, err)
	}
	if !fullSHAPattern.MatchString(s.head) || branch == "" {
		return s, fmt.Errorf("PR #%d has no usable head (%q) or base (%q)", prNumber, s.head, branch)
	}
	if err := c.Git.FetchPRForCoverage("origin", branch, prNumber); err != nil {
		return s, fmt.Errorf("fetching PR #%d and its base: %w", prNumber, err)
	}
	s.base = "refs/remotes/origin/" + branch
	if s.patchID, err = c.Git.OwnDiffID(s.base, s.head); err != nil {
		return s, fmt.Errorf("computing PR #%d own-diff patch-id: %w", prNumber, err)
	}
	return s, nil
}

// staleReason says why record no longer covers s, or "" when it does.
func (c *ApprovalCoverage) staleReason(record *ApprovalHandoff, s coverageState) (string, error) {
	if !fullSHAPattern.MatchString(record.SHA) {
		return fmt.Sprintf("the recorded handoff SHA %q is not a commit ID", record.SHA), nil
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
	if record.PatchID != s.patchID {
		return fmt.Sprintf("the PR's own diff changed between the handoff at %s and head %s",
			shortSHA(record.SHA), shortSHA(s.head)), nil
	}
	return "", nil
}

// rehandoff records the current head and re-requests the approver, returning
// the refusal. The record is saved first so a failed request is not repeated on
// every poll; the refusal says when it must be requested by hand.
func (c *ApprovalCoverage) rehandoff(prNumber int, s coverageState, now time.Time, reason string) error {
	if err := c.Store.Save(prNumber, ApprovalHandoff{SHA: s.head, PatchID: s.patchID, At: now}); err != nil {
		return fmt.Errorf("PR #%d approval is not proven (%s), and recording a new handoff failed: %w", prNumber, reason, err)
	}
	action := "a new approval is required"
	if c.Approver != "" {
		if err := c.Provider.RequestReview(prNumber, []string{c.Approver}); err != nil {
			action = fmt.Sprintf("re-requesting %s FAILED (%v); request the review by hand", c.Approver, err)
		} else {
			action = "re-requested review from " + c.Approver
		}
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
	at, err := time.Parse(time.RFC3339, fields.ApprovalHandoffAt)
	if err != nil || fields.ApprovalHandoffSHA == "" || fields.ApprovalHandoffPatchID == "" {
		return nil, nil // absent or partial: treated as never handed off
	}
	return &ApprovalHandoff{SHA: fields.ApprovalHandoffSHA, PatchID: fields.ApprovalHandoffPatchID, At: at}, nil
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
	fields.ApprovalHandoffAt = h.At.UTC().Format(time.RFC3339)
	desc := beads.SetMRFields(issue, fields)
	return s.beads.Update(id, beads.UpdateOptions{Description: &desc})
}
