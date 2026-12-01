package refinery

import (
	"fmt"
	"strings"
	"time"

	"github.com/steveyegge/gastown/internal/git"
)

// githubPRProvider implements PRProvider using the gh CLI via git.Git.
type githubPRProvider struct {
	git *git.Git
}

func newGitHubPRProvider(g *git.Git) PRProvider {
	return &githubPRProvider{git: g}
}

func (p *githubPRProvider) FindPRNumber(branch string) (int, error) {
	return p.git.FindPRNumber(branch)
}

func (p *githubPRProvider) IsPRApproved(prNumber int) (bool, error) {
	return p.git.IsPRApproved(prNumber)
}

func (p *githubPRProvider) IsPRApprovedBy(prNumber int, user string) (bool, error) {
	return p.git.GhPrApprovedBy(prNumber, user)
}

// PRAuthor implements HeadApprovalChecker.
func (p *githubPRProvider) PRAuthor(prNumber int) (string, error) {
	return p.git.GhPrAuthor(prNumber)
}

// HeadApprovalTime implements HeadApprovalChecker.
func (p *githubPRProvider) HeadApprovalTime(prNumber int, user, sha string) (time.Time, error) {
	return p.git.GhPrApprovalTimeAtSHA(prNumber, user, sha)
}

func (p *githubPRProvider) MergePR(prNumber int, method string) (string, error) {
	return p.git.GhPrMerge(prNumber, method)
}

func (p *githubPRProvider) MergePRAtHead(prNumber int, method, head string) (string, error) {
	return p.git.GhPrMergeAtHead(prNumber, method, head)
}

func (p *githubPRProvider) BaseBranch(prNumber int) (string, error) {
	return p.git.GhPrBaseBranch(prNumber)
}

func (p *githubPRProvider) ApprovalTimes(prNumber int) (map[string]time.Time, error) {
	return p.git.GhPrApprovalTimes(prNumber)
}

func (p *githubPRProvider) CreatePR(opts CreatePROptions) (int, string, error) {
	return p.git.GhPrCreate(opts.Branch, opts.Base, opts.Title, opts.Body)
}

func (p *githubPRProvider) RequestReview(prNumber int, reviewers []string) error {
	return p.git.GhPrRequestReview(prNumber, reviewers)
}

func (p *githubPRProvider) ChangesRequestedReviewers(prNumber int) ([]string, error) {
	return p.git.GhPrChangesRequestedReviewers(prNumber)
}

func (p *githubPRProvider) UnresolvedThreads(prNumber int) ([]ReviewThread, error) {
	threads, err := p.git.GhPrUnresolvedThreads(prNumber)
	if err != nil {
		return nil, err
	}
	return gitReviewThreadsToProvider(threads), nil
}

func (p *githubPRProvider) AllThreads(prNumber int) ([]ReviewThread, error) {
	threads, err := p.git.GhPrReviewThreads(prNumber)
	if err != nil {
		return nil, err
	}
	return gitReviewThreadsToProvider(threads), nil
}

func (p *githubPRProvider) CreatedAt(prNumber int) (time.Time, error) {
	return p.git.GhPrCreatedAt(prNumber)
}

// IsDraft implements PRDraftChecker.
func (p *githubPRProvider) IsDraft(prNumber int) (bool, error) {
	return p.git.GhPrIsDraft(prNumber)
}

func (p *githubPRProvider) CountApprovals(prNumber int) (int, error) {
	return p.git.GhPrApprovalCount(prNumber)
}

func (p *githubPRProvider) ChecksRollup(prNumber int) (string, bool, error) {
	return p.git.GhPrChecksRollup(prNumber)
}

func (p *githubPRProvider) PostComment(prNumber int, body string) error {
	return p.git.GhPrComment(prNumber, body)
}

func (p *githubPRProvider) HasReviewFrom(prNumber int, user string) (bool, error) {
	return p.git.GhPrHasReviewFrom(prNumber, user)
}

func (p *githubPRProvider) ListReviewAuthors(prNumber int) ([]string, error) {
	return p.git.GhPrReviewAuthors(prNumber)
}

func (p *githubPRProvider) HasReviewFromOnSHA(prNumber int, user, sha string) (bool, error) {
	return p.git.GhPrHasReviewFromOnSHA(prNumber, user, sha)
}

func (p *githubPRProvider) CurrentHeadSHA(prNumber int) (string, error) {
	return p.git.GhPrHeadSHA(prNumber)
}

func (p *githubPRProvider) DismissChangesRequestedReviews(prNumber int, user, message string) error {
	// Refuse to run without an identity rather than treating "" as "everyone":
	// dismissing every changes-request on the PR would clear a human reviewer's
	// block, which is exactly the outcome this must never produce.
	if strings.TrimSpace(user) == "" {
		return fmt.Errorf("DismissChangesRequestedReviews: user must be non-empty")
	}
	reviews, err := p.git.GhPrReviews(prNumber)
	if err != nil {
		return err
	}
	for _, r := range reviews {
		if !strings.EqualFold(r.State, "CHANGES_REQUESTED") {
			continue
		}
		if !strings.EqualFold(r.User.Login, user) {
			continue
		}
		if derr := p.git.GhPrDismissReview(prNumber, r.ID, message); derr != nil {
			return derr
		}
	}
	return nil
}

func (p *githubPRProvider) SubmitReview(prNumber int, in SubmitReviewInput) error {
	comments := make([]git.GhReviewComment, len(in.Comments))
	for i, c := range in.Comments {
		comments[i] = git.GhReviewComment{Path: c.Path, Line: c.Line, Body: c.Body}
	}
	return p.git.GhPrSubmitReview(prNumber, in.CommitID, in.Body, in.Event, comments)
}
