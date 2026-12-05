package refinery

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/steveyegge/gastown/internal/beads"
	gitpkg "github.com/steveyegge/gastown/internal/git"
)

// coverageFixture is a PR branch in a real repository, with the clone the gate
// inspects it from and a fake GitHub for reviews.
type coverageFixture struct {
	t     *testing.T
	work  string // where the author commits
	gate  *ApprovalCoverage
	prov  *coverageProvider
	store *memHandoffStore
	now   time.Time
}

type coverageProvider struct {
	PRProvider // nil: any other method is unexpected
	head       func() string
	approvals  map[string]gitpkg.PRApproval
	requested  []string
	baseBranch string // the PR's base on "GitHub"; the author can change it
	failFor    string // RequestReview fails for this login
	// retargetTo, when set, is the base from the second BaseBranch read on.
	retargetTo string
}

func (p *coverageProvider) CurrentHeadSHA(int) (string, error) { return p.head(), nil }
func (p *coverageProvider) BaseBranch(int) (string, error) {
	base := p.baseBranch
	if p.retargetTo != "" {
		p.baseBranch = p.retargetTo
	}
	return base, nil
}
func (p *coverageProvider) Approvals(int) (map[string]gitpkg.PRApproval, error) {
	return p.approvals, nil
}
func (p *coverageProvider) RequestReview(_ int, users []string) error {
	if slices.Contains(users, p.failFor) {
		return errors.New("not a collaborator")
	}
	p.requested = append(p.requested, users...)
	return nil
}

type memHandoffStore struct{ h *ApprovalHandoff }

func (s *memHandoffStore) Load(int) (*ApprovalHandoff, error) { return s.h, nil }
func (s *memHandoffStore) Save(_ int, h ApprovalHandoff) error {
	s.h = &h
	return nil
}

const fileBody = "one\ntwo\nthree\nfour\nfive\nsix\nseven\neight\nnine\nten\neleven\ntwelve\n"

func newCoverageFixture(t *testing.T) *coverageFixture {
	t.Helper()
	root := t.TempDir()
	origin, work, clone := filepath.Join(root, "origin.git"), filepath.Join(root, "work"), filepath.Join(root, "clone")
	f := &coverageFixture{t: t, work: work, now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	f.git(root, "init", "--bare", "-b", "main", origin)
	f.git(root, "clone", origin, work)
	f.write("app.txt", fileBody)
	f.commit("base")
	f.git(work, "push", "origin", "HEAD:main")
	f.git(root, "clone", origin, clone)
	f.git(work, "checkout", "-b", "feature")
	f.write("app.txt", strings.Replace(fileBody, "two\n", "two (feature)\n", 1))
	f.commit("feature change")
	f.push()

	f.prov = &coverageProvider{
		baseBranch: "main",
		head:       func() string { return f.git(work, "rev-parse", "feature") },
		approvals:  map[string]gitpkg.PRApproval{},
	}
	f.store = &memHandoffStore{}
	f.gate = &ApprovalCoverage{
		Provider: f.prov,
		Git:      gitpkg.NewGit(clone),
		Store:    f.store,
		Approver: "Kevin",
		Target:   func(int) (string, error) { return "main", nil },
		Now:      func() time.Time { return f.now },
	}
	return f
}

func (f *coverageFixture) git(dir string, args ...string) string {
	f.t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false"}, args...)...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		f.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (f *coverageFixture) write(name, body string) {
	f.t.Helper()
	if err := os.WriteFile(filepath.Join(f.work, name), []byte(body), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

func (f *coverageFixture) commit(msg string) {
	f.git(f.work, "add", "-A")
	f.git(f.work, "commit", "-m", msg)
}

func (f *coverageFixture) push() {
	f.git(f.work, "push", "--force", "origin", "feature:refs/heads/feature", "feature:refs/pull/1/head")
}

// advanceMain commits to main and leaves the work tree back on feature.
func (f *coverageFixture) advanceMain(name, body string) {
	f.git(f.work, "checkout", "main")
	f.write(name, body)
	f.commit("main moves " + name)
	f.git(f.work, "push", "origin", "main")
	f.git(f.work, "checkout", "feature")
}

// handoffThenApprove records the current head and has the approver approve it.
func (f *coverageFixture) handoffThenApprove() {
	f.t.Helper()
	f.refused("no record")
	f.approve("kevin", f.prov.head())
}

// approve has login approve commit, an hour after the last thing that happened.
func (f *coverageFixture) approve(login, commit string) {
	f.now = f.now.Add(time.Hour)
	f.prov.approvals[login] = gitpkg.PRApproval{At: f.now, CommitID: commit}
	f.prov.requested = nil
}

func (f *coverageFixture) refused(wants ...string) {
	f.t.Helper()
	head, err := f.gate.Check(1)
	var needs *NeedsApprovalError
	if !errors.As(err, &needs) {
		f.t.Fatalf("Check = %q, %v; want *NeedsApprovalError", head, err)
	}
	for _, want := range wants {
		if !strings.Contains(err.Error(), want) {
			f.t.Errorf("refusal %q does not mention %q", err, want)
		}
	}
}

// wrongBase asserts that Check refuses because the PR's base is current.
func (f *coverageFixture) wrongBase(current string) {
	f.t.Helper()
	head, err := f.gate.Check(1)
	var mismatch *PRBaseMismatchError
	var needs *NeedsApprovalError
	if !errors.As(err, &mismatch) || errors.As(err, &needs) {
		f.t.Fatalf("Check = %q, %v; want *PRBaseMismatchError", head, err)
	}
	if mismatch.Current != current || mismatch.Recorded != "main" {
		f.t.Errorf("mismatch = %+v, want current %s, recorded main", *mismatch, current)
	}
}

func (f *coverageFixture) passes() {
	f.t.Helper()
	head, err := f.gate.Check(1)
	if err != nil || head != f.prov.head() {
		f.t.Fatalf("Check = %q, %v; want head %q", head, err, f.prov.head())
	}
}

func TestApprovalCoverage_UnchangedHeadPasses(t *testing.T) {
	f := newCoverageFixture(t)
	f.handoffThenApprove()
	f.passes()
}

func TestApprovalCoverage_CleanBaseMergePasses(t *testing.T) {
	f := newCoverageFixture(t)
	f.handoffThenApprove()
	f.advanceMain("other.txt", "unrelated\n")
	f.advanceMain("app.txt", strings.Replace(fileBody, "eleven\n", "eleven (main)\n", 1))
	f.git(f.work, "merge", "--no-edit", "main")
	f.push()
	f.passes()
	if len(f.prov.requested) != 0 {
		t.Errorf("re-requested %v after a clean base merge", f.prov.requested)
	}
}

// A base merge that changes only the lines around the PR's entry, as a busy
// CHANGELOG does, leaves the approval standing.
func TestApprovalCoverage_BaseMergeMovingOnlyContextPasses(t *testing.T) {
	f := newCoverageFixture(t)
	f.handoffThenApprove()
	// Line 4 is inside the three-line context of the PR's change to line 2.
	f.advanceMain("app.txt", strings.Replace(fileBody, "four\n", "four (main)\n", 1))
	f.git(f.work, "merge", "--no-edit", "main")
	f.push()
	f.passes()
}

func TestApprovalCoverage_NonMergeCommitRefused(t *testing.T) {
	f := newCoverageFixture(t)
	f.handoffThenApprove()
	f.write("app.txt", fileBody)
	f.commit("auto-save reverts the fix")
	f.push()
	sha := f.prov.head()
	// Neither the PR-authored subject nor anything but the SHA is repeated.
	f.refused("clean merges", sha[:7], "re-requested review from Kevin")
	f.gate.Out = nil
	if _, err := f.gate.Check(1); err != nil && strings.Contains(err.Error(), "auto-save") {
		t.Errorf("refusal repeats a PR-authored commit subject: %v", err)
	}
	if len(f.prov.requested) != 1 {
		t.Errorf("requested = %v, want one re-request", f.prov.requested)
	}
	// The old approval stays dead; only one submitted after the new record counts.
	f.refused("submitted after the review handoff")
	if len(f.prov.requested) != 1 {
		t.Errorf("requested = %v, want no repeat while waiting", f.prov.requested)
	}
	f.approve("kevin", f.prov.head())
	f.passes()
}

func TestApprovalCoverage_ConflictResolvingMergeRefused(t *testing.T) {
	f := newCoverageFixture(t)
	f.handoffThenApprove()
	f.advanceMain("app.txt", strings.Replace(fileBody, "two\n", "two (main)\n", 1))
	merge := exec.Command("git", "-c", "user.name=t", "-c", "user.email=t@example.com", "merge", "main")
	merge.Dir = f.work
	if out, err := merge.CombinedOutput(); err == nil {
		t.Fatalf("merge was expected to conflict:\n%s", out)
	}
	f.write("app.txt", strings.Replace(fileBody, "two\n", "two (resolved)\n", 1))
	f.commit("merge main, resolving")
	f.push()
	f.refused("clean merges")
}

func TestApprovalCoverage_EvilMergeChangesRefused(t *testing.T) {
	for name, tamper := range map[string]func(*coverageFixture){
		"whitespace only": func(f *coverageFixture) {
			f.write("app.txt", strings.Replace(fileBody, "two\n", "  two (feature)\n", 1))
		},
		"mode only": func(f *coverageFixture) {
			f.git(f.work, "update-index", "--chmod=+x", "app.txt")
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newCoverageFixture(t)
			f.handoffThenApprove()
			f.advanceMain("other.txt", "unrelated\n")
			f.git(f.work, "merge", "--no-commit", "main")
			tamper(f)
			if name == "whitespace only" {
				f.git(f.work, "add", "app.txt")
			}
			f.git(f.work, "commit", "-m", "merge main")
			f.push()
			f.refused("clean merges")
		})
	}
}

func TestApprovalCoverage_RewrittenBranchRefused(t *testing.T) {
	f := newCoverageFixture(t)
	f.handoffThenApprove()
	f.git(f.work, "commit", "--amend", "-m", "feature change, reworded")
	f.push()
	f.refused("rewritten")
}

func TestApprovalCoverage_MergeOfNonBaseBranchRefused(t *testing.T) {
	f := newCoverageFixture(t)
	f.handoffThenApprove()
	f.git(f.work, "checkout", "-b", "side", "main")
	f.write("side.txt", "side\n")
	f.commit("side work")
	f.git(f.work, "checkout", "feature")
	f.git(f.work, "merge", "--no-ff", "--no-edit", "side")
	f.push()
	f.refused("clean merges")
}

func TestApprovalCoverage_ApprovalBeforeHandoffDoesNotCount(t *testing.T) {
	f := newCoverageFixture(t)
	f.prov.approvals["kevin"] = gitpkg.PRApproval{At: f.now.Add(-time.Hour), CommitID: f.prov.head()}
	f.refused("no record")
	f.refused("submitted after the review handoff")
}

func TestApprovalCoverage_CountGate(t *testing.T) {
	f := newCoverageFixture(t)
	f.gate.Approver, f.gate.MinApprovals = "", 2
	f.refused("no record")
	head := f.prov.head()
	f.now = f.now.Add(time.Hour)
	f.prov.approvals["a"] = gitpkg.PRApproval{At: f.now, CommitID: head}
	f.prov.approvals["b"] = gitpkg.PRApproval{At: f.now.Add(-2 * time.Hour), CommitID: head}
	f.refused("1 of 2")
	f.prov.approvals["b"] = gitpkg.PRApproval{At: f.now, CommitID: head}
	f.passes()
}

func TestApprovalCoverage_RecordHandoffKeepsACoveringRecord(t *testing.T) {
	f := newCoverageFixture(t)
	if err := f.gate.RecordHandoff(1); err != nil {
		t.Fatal(err)
	}
	first := *f.store.h
	f.now = f.now.Add(time.Hour)
	if err := f.gate.RecordHandoff(1); err != nil {
		t.Fatal(err)
	}
	if *f.store.h != first {
		t.Errorf("record moved from %+v to %+v with the head unchanged", first, *f.store.h)
	}
}

func TestApprovalCoverage_NoGateAndUnprovableProvider(t *testing.T) {
	if head, err := (&ApprovalCoverage{}).Check(1); head != "" || err != nil {
		t.Errorf("no gate: Check = %q, %v", head, err)
	}
	_, err := (&ApprovalCoverage{Provider: &fakePRProvider{}, Approver: "k"}).Check(1)
	if !errors.Is(err, ErrUnsupported) {
		t.Errorf("provider without coverage support: err = %v, want ErrUnsupported", err)
	}
}

// An approver on a stale page approves X after the re-handoff for Y. The
// approval is newer than the handoff but names code that is not being merged.
func TestApprovalCoverage_StalePageApprovalOfOlderHeadRefused(t *testing.T) {
	f := newCoverageFixture(t)
	f.handoffThenApprove()
	x := f.prov.head()
	f.write("app.txt", strings.Replace(fileBody, "nine\n", "nine (unreviewed)\n", 1))
	f.commit("push after the first handoff")
	f.push()
	y := f.prov.head()
	f.refused("re-requested review from Kevin")
	f.approve("kevin", x) // the stale page
	f.refused("approval names commit "+x[:7], "after which commits other than clean merges", y[:7])
	f.approve("kevin", y)
	f.passes()
}

func TestApprovalCoverage_StalePageApprovalCountsNoTowardsMinimum(t *testing.T) {
	f := newCoverageFixture(t)
	f.gate.Approver, f.gate.MinApprovals = "", 1
	f.refused("no record")
	x := f.prov.head()
	f.write("app.txt", strings.Replace(fileBody, "nine\n", "nine (unreviewed)\n", 1))
	f.commit("push")
	f.push()
	f.refused("clean merges") // re-handoff for Y
	f.approve("someone", x)
	f.refused("0 of 1")
	f.approve("someone", f.prov.head())
	f.passes()
}

func TestApprovalCoverage_ApprovalNamingUnknownCommitRefused(t *testing.T) {
	f := newCoverageFixture(t)
	f.refused("no record")
	for _, id := range []string{strings.Repeat("0", 40), "not-a-sha", "--upload-pack=x", ""} {
		f.approve("kevin", id)
		f.refused("submitted after the review handoff")
	}
}

// A hand-resolved base merge that relocates the PR's added lines keeps the
// -U0 own-diff fingerprint, so only the tree comparison catches it.
func TestApprovalCoverage_ManuallyResolvedMergeThatRelocatesLinesRefused(t *testing.T) {
	f := newCoverageFixture(t)
	f.write("app.txt", strings.Replace(strings.Replace(fileBody, "two\n", "two (feature)\n", 1), "four\n", "four\nadded by the PR\n", 1))
	f.commit("add a line")
	f.push()
	before := f.prov.head()
	f.handoffThenApprove()

	f.advanceMain("other.txt", "unrelated\n")
	f.git(f.work, "merge", "--no-commit", "main")
	f.write("app.txt", strings.Replace(strings.Replace(fileBody, "two\n", "two (feature)\n", 1), "ten\n", "ten\nadded by the PR\n", 1))
	f.git(f.work, "add", "app.txt")
	f.git(f.work, "commit", "-m", "merge main")
	f.push()

	f.refused("clean merges", f.prov.head()[:7]) // also fetches the new head

	// The premise: the own-diff fingerprint cannot tell these apart.
	g := f.gate.Git
	base := "refs/remotes/origin/main"
	a, errA := g.OwnDiffID(base, before)
	b, errB := g.OwnDiffID(base, f.prov.head())
	if errA != nil || errB != nil || a != b {
		t.Fatalf("fingerprints %q (%v) and %q (%v) should be equal for this case", a, errA, b, errB)
	}
}

func TestApprovalCoverage_OctopusMergeRefused(t *testing.T) {
	f := newCoverageFixture(t)
	f.handoffThenApprove()
	f.advanceMain("one.txt", "1\n")
	f.git(f.work, "checkout", "-b", "other-main", "main~1")
	f.write("two.txt", "2\n")
	f.commit("other")
	f.git(f.work, "checkout", "feature")
	f.git(f.work, "merge", "--no-edit", "main", "other-main")
	f.push()
	f.refused("clean merges")
}

// addedLine is what the relocation tests add to the PR, at different places.
const addedLine = "added by the PR\n"

func (f *coverageFixture) bodyWithLineAfter(anchor string) string {
	return strings.Replace(strings.Replace(fileBody, "two\n", "two (feature)\n", 1), anchor+"\n", anchor+"\n"+addedLine, 1)
}

// A force-push that relocates the PR's lines keeps the -U0 fingerprint, so an
// approval of the old commit from a stale page must be refused by ancestry.
func TestApprovalCoverage_ForcePushRelocationApprovedFromStalePageRefused(t *testing.T) {
	f := newCoverageFixture(t)
	f.write("app.txt", f.bodyWithLineAfter("four"))
	f.commit("add a line")
	f.push()
	x := f.prov.head()
	f.handoffThenApprove()

	f.git(f.work, "reset", "--hard", "HEAD~1")
	f.write("app.txt", f.bodyWithLineAfter("ten"))
	f.commit("add a line, elsewhere")
	f.push()
	y := f.prov.head()
	if x == y {
		t.Fatal("force-push did not change the head")
	}
	f.refused("rewritten", "re-requested review from Kevin")

	// The premise: the fingerprint alone cannot tell X from Y.
	base := "refs/remotes/origin/main"
	a, errA := f.gate.Git.OwnDiffID(base, x)
	b, errB := f.gate.Git.OwnDiffID(base, y)
	if errA != nil || errB != nil || a != b {
		t.Fatalf("fingerprints %q (%v) and %q (%v) should be equal for this case", a, errA, b, errB)
	}

	f.approve("kevin", x) // the stale page
	f.refused("approval names commit "+x[:7], "does not build on", y[:7])
	f.approve("kevin", y)
	f.passes()
}

// An approval of the commit the approver was handed still covers a head that
// has since taken only clean base merges.
func TestApprovalCoverage_ApprovalOfAncestorBehindCleanBaseMergeCovers(t *testing.T) {
	f := newCoverageFixture(t)
	f.refused("no record")
	x := f.prov.head()
	f.advanceMain("other.txt", "unrelated\n")
	f.git(f.work, "merge", "--no-edit", "main")
	f.push()
	f.approve("kevin", x) // the approver's page predates the clean merge
	f.passes()
	if len(f.prov.requested) != 0 {
		t.Errorf("re-requested %v after a clean base merge", f.prov.requested)
	}
}

// A hand-resolved merge after the approved commit that keeps the fingerprint
// is not covered by an approval of the commit before it.
func TestApprovalCoverage_ApprovalOfAncestorBehindHandResolvedMergeRefused(t *testing.T) {
	f := newCoverageFixture(t)
	f.write("app.txt", f.bodyWithLineAfter("four"))
	f.commit("add a line")
	f.push()
	x := f.prov.head()
	f.refused("no record")

	f.advanceMain("other.txt", "unrelated\n")
	f.git(f.work, "merge", "--no-commit", "main")
	f.write("app.txt", f.bodyWithLineAfter("ten"))
	f.git(f.work, "add", "app.txt")
	f.git(f.work, "commit", "-m", "merge main")
	f.push()
	y := f.prov.head()
	f.refused("clean merges", "re-requested review from Kevin") // re-handoff for Y

	f.approve("kevin", x) // the stale page
	f.refused("approval names commit "+x[:7], "after which commits other than clean merges", y[:7])
	f.approve("kevin", y)
	f.passes()
}

// retargetPayload pushes a branch made of main plus an unreviewed file, and
// merges it cleanly into the PR branch.
func (f *coverageFixture) retargetPayload() {
	f.git(f.work, "checkout", "-b", "payload", "main")
	f.write("payload.txt", "unreviewed\n")
	f.commit("payload")
	f.git(f.work, "push", "origin", "payload")
	f.git(f.work, "checkout", "feature")
	f.git(f.work, "merge", "--no-ff", "--no-edit", "payload")
	f.push()
}

func TestApprovalCoverage_RetargetAfterRecordRefused(t *testing.T) {
	f := newCoverageFixture(t)
	f.handoffThenApprove()
	record := *f.store.h
	f.retargetPayload()
	f.prov.baseBranch = "payload"

	f.wrongBase("payload")
	if *f.store.h != record || len(f.prov.requested) != 0 {
		t.Errorf("a retargeted PR changed the record (%+v) or requested %v", *f.store.h, f.prov.requested)
	}
	if err := f.gate.RecordHandoff(1); err == nil {
		t.Error("RecordHandoff accepted a retargeted PR")
	}

	// Switching the base back does not make the payload count as base content.
	f.prov.baseBranch = "main"
	f.refused("clean merges")
}

func TestApprovalCoverage_RetargetWithUnchangedHeadRefused(t *testing.T) {
	f := newCoverageFixture(t)
	f.handoffThenApprove()
	f.git(f.work, "push", "origin", "main:refs/heads/other")
	f.prov.baseBranch = "other"
	f.wrongBase("other")
}

// The expected target moving, say by an operator editing the MR, voids the
// record even though the PR's base agrees with it.
func TestApprovalCoverage_RecordedForAnotherBaseRefused(t *testing.T) {
	f := newCoverageFixture(t)
	f.handoffThenApprove()
	f.git(f.work, "push", "origin", "main:refs/heads/release")
	f.prov.baseBranch = "release"
	f.gate.Target = func(int) (string, error) { return "release", nil }
	f.refused("recorded against base main")
}

func TestApprovalCoverage_RewoundTargetRefused(t *testing.T) {
	f := newCoverageFixture(t)
	f.advanceMain("other.txt", "unrelated\n")
	f.git(f.work, "merge", "--no-edit", "main")
	f.push()
	f.handoffThenApprove()
	f.git(f.work, "push", "--force", "origin", "main~1:refs/heads/main")
	f.refused("no longer contains")
}

func TestApprovalCoverage_NoTargetFailsClosed(t *testing.T) {
	f := newCoverageFixture(t)
	f.gate.Target = nil
	if head, err := f.gate.Check(1); err == nil {
		t.Fatalf("Check = %q with no expected target", head)
	}
}

func TestApprovalCoverage_RehandoffRerequestsEveryDroppedApprover(t *testing.T) {
	for name, record := range map[string]func(*coverageFixture){
		"check": func(f *coverageFixture) { f.refused("no record") },
		"record handoff": func(f *coverageFixture) {
			if err := f.gate.RecordHandoff(1); err != nil {
				f.t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newCoverageFixture(t)
			f.gate.Approver, f.gate.MinApprovals = "", 2
			for _, login := range []string{"b", "a"} {
				f.prov.approvals[login] = gitpkg.PRApproval{At: f.now.Add(-time.Hour), CommitID: f.prov.head()}
			}
			record(f)
			if got := strings.Join(f.prov.requested, ","); got != "a,b" {
				t.Errorf("requested = %q, want a,b", got)
			}
		})
	}
}

func TestApprovalCoverage_RehandoffRequestsApproverOnceAndReportsFailures(t *testing.T) {
	f := newCoverageFixture(t)
	f.gate.MinApprovals = 2
	for _, login := range []string{"kevin", "app", "other"} {
		f.prov.approvals[login] = gitpkg.PRApproval{At: f.now.Add(-time.Hour), CommitID: f.prov.head()}
	}
	f.prov.failFor = "app"
	f.refused("re-requested review from Kevin, other", "re-requesting app FAILED")
	if got := strings.Join(f.prov.requested, ","); got != "Kevin,other" {
		t.Errorf("requested = %q, want Kevin,other", got)
	}
}

func TestMRTarget(t *testing.T) {
	mr := func(desc string) *beads.Issue { return &beads.Issue{ID: "gt-mr-1", Description: desc} }
	for name, tc := range map[string]struct {
		issue   *beads.Issue
		err     error
		want    string
		wantErr bool
	}{
		"default target":  {issue: mr("target: main\nreview_pr: 1"), want: "main"},
		"allowed target":  {issue: mr("target: release\nreview_pr: 1"), want: "release"},
		"another target":  {issue: mr("target: payload\nreview_pr: 1"), wantErr: true},
		"no target":       {issue: mr("branch: x\nreview_pr: 1"), want: "main"},
		"no MR":           {want: "main"},
		"another PR's MR": {issue: mr("target: release\nreview_pr: 2"), wantErr: true},
		"lookup failure":  {err: errors.New("beads down"), wantErr: true},
	} {
		for _, mrID := range []string{"", "gt-mr-1"} {
			find := func(int) (*beads.Issue, error) { return tc.issue, tc.err }
			show := func(string) (*beads.Issue, error) { return tc.issue, tc.err }
			got, err := mrTarget(find, show, mrID, "main", []string{"release"})(1)
			if got != tc.want || (err != nil) != tc.wantErr {
				t.Errorf("%s (mrID %q) = %q, %v; want %q, error %v", name, mrID, got, err, tc.want, tc.wantErr)
			}
		}
	}
}

func TestApprovalCoverage_RetargetAwayAndBack(t *testing.T) {
	f := newCoverageFixture(t)
	f.handoffThenApprove()
	f.git(f.work, "push", "origin", "main:refs/heads/other")

	f.prov.baseBranch = "other"
	f.wrongBase("other")
	f.prov.baseBranch = "main"
	f.passes()

	// Retargeted while the gate is running: the last read refuses.
	f.prov.retargetTo = "other"
	f.wrongBase("other")
}

func TestApprovalCoverage_ForwardBaseMovePasses(t *testing.T) {
	f := newCoverageFixture(t)
	f.handoffThenApprove()
	f.advanceMain("other.txt", "unrelated\n")
	f.passes()
	if len(f.prov.requested) != 0 {
		t.Errorf("re-requested %v after the base moved forward", f.prov.requested)
	}
}

// legacy turns the stored record into one written without the base fields.
func (f *coverageFixture) legacy() {
	f.store.h.Base, f.store.h.BaseSHA = "", ""
}

func TestApprovalCoverage_RecordWithoutBaseIsFilledAndKeepsApprovals(t *testing.T) {
	for name, run := range map[string]func(*coverageFixture){
		"check": func(f *coverageFixture) { f.passes() },
		"record handoff": func(f *coverageFixture) {
			if err := f.gate.RecordHandoff(1); err != nil {
				f.t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newCoverageFixture(t)
			f.handoffThenApprove()
			want := *f.store.h
			f.legacy()
			f.advanceMain("other.txt", "unrelated\n")
			f.git(f.work, "merge", "--no-edit", "main")
			f.push()

			run(f)
			if *f.store.h != want || len(f.prov.requested) != 0 {
				t.Errorf("record = %+v, requested %v; want %+v and no request", *f.store.h, f.prov.requested, want)
			}
		})
	}
}

func TestApprovalCoverage_RecordWithoutBaseDoesNotCoverNewCommits(t *testing.T) {
	f := newCoverageFixture(t)
	f.handoffThenApprove()
	f.legacy()
	f.write("app.txt", "changed\n")
	f.commit("more")
	f.push()
	f.refused("clean merges")
}

func TestApprovalCoverage_UnavailableRecordedCommitNeedsNewHandoff(t *testing.T) {
	gone := strings.Repeat("a", 40)
	for name, tc := range map[string]struct {
		edit func(*coverageFixture)
		want string
	}{
		"base":                          {func(f *coverageFixture) { f.store.h.BaseSHA = gone }, "base recorded at the handoff"},
		"head of a record without base": {func(f *coverageFixture) { f.legacy(); f.store.h.SHA = gone }, "handed-off commit"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newCoverageFixture(t)
			f.handoffThenApprove()
			tc.edit(f)
			f.refused(tc.want, "no longer available")
			f.approve("kevin", f.prov.head())
			f.passes()
		})
	}
}

func TestApprovalCoverage_MergeRereadsTheBase(t *testing.T) {
	f := newCoverageFixture(t)
	f.handoffThenApprove()
	head, err := f.gate.Check(1)
	if err != nil {
		t.Fatal(err)
	}
	f.prov.baseBranch = "other"
	// The fake has no merge method, so reaching the merge call would panic.
	var mismatch *PRBaseMismatchError
	if _, err := f.gate.Merge(1, "squash", head); !errors.As(err, &mismatch) {
		t.Fatalf("Merge = %v, want *PRBaseMismatchError", err)
	}
}

func TestHandoffFromFields(t *testing.T) {
	full := beads.MRFields{
		ApprovalHandoffSHA: "s", ApprovalHandoffPatchID: "p", ApprovalHandoffBase: "main",
		ApprovalHandoffBaseSHA: "b", ApprovalHandoffAt: "2026-01-01T00:00:00Z",
	}
	without := full
	without.ApprovalHandoffBase, without.ApprovalHandoffBaseSHA = "", ""
	half := full
	half.ApprovalHandoffBaseSHA = ""
	if handoffFromFields(&full) == nil || handoffFromFields(&without) == nil {
		t.Error("a complete record, with or without both base fields, was dropped")
	}
	if h := handoffFromFields(&half); h != nil {
		t.Errorf("half a base = %+v, want no record", *h)
	}
}

// An approval given between an early record and the gate's first run counts, and
// stops counting once the PR's own diff changes.
func TestApprovalCoverage_ApprovalBeforeFirstCheckCountsAfterEarlyRecord(t *testing.T) {
	f := newCoverageFixture(t)
	record := func() {
		t.Helper()
		if err := f.gate.RecordHandoff(1); err != nil {
			t.Fatalf("RecordHandoff: %v", err)
		}
	}
	record()
	f.approve("kevin", f.prov.head())
	f.passes()

	f.write("fix.txt", "review fix\n")
	f.commit("review fix")
	f.push()
	f.now = f.now.Add(time.Hour)
	record()
	f.approve("kevin", f.prov.head())
	f.passes()

	f.write("more.txt", "unreviewed\n")
	f.commit("unreviewed change")
	f.push()
	f.refused("pushed after the handoff")
}

// Recording alone asks nobody; the gate then asks the approver once, though the
// record it finds already covers the head.
func TestApprovalCoverage_ApproverRequestedByGateNotByRecord(t *testing.T) {
	f := newCoverageFixture(t)
	if err := f.gate.RecordHandoff(1); err != nil {
		t.Fatal(err)
	}
	if len(f.prov.requested) != 0 {
		t.Fatalf("RecordHandoff requested %v, want nobody", f.prov.requested)
	}
	at := f.store.h.At
	f.now = f.now.Add(time.Hour)
	f.refused("requested review from Kevin")
	f.refused("submitted after the review handoff")
	if err := f.gate.RecordHandoff(1); err != nil {
		t.Fatal(err)
	}
	f.refused("submitted after the review handoff")
	if got := strings.Join(f.prov.requested, ","); got != "Kevin" {
		t.Errorf("requested = %q, want Kevin once", got)
	}
	if !f.store.h.At.Equal(at) {
		t.Errorf("record time moved from %s to %s, which would drop approvals", at, f.store.h.At)
	}
}

func TestApprovalCoverage_FailedFirstRequestIsReportedAndNotRepeated(t *testing.T) {
	f := newCoverageFixture(t)
	if err := f.gate.RecordHandoff(1); err != nil {
		t.Fatal(err)
	}
	f.prov.failFor = "Kevin"
	f.refused("requesting Kevin FAILED", "by hand")
	f.prov.failFor = ""
	f.refused()
	if len(f.prov.requested) != 0 {
		t.Errorf("requested = %v, want no retry", f.prov.requested)
	}
}

func TestApprovalCoverage_NewRecordRerequestsOnlyDroppedApprovals(t *testing.T) {
	f := newCoverageFixture(t)
	record := func() {
		t.Helper()
		if err := f.gate.RecordHandoff(1); err != nil {
			t.Fatalf("RecordHandoff: %v", err)
		}
	}
	record()
	f.approve("kevin", f.prov.head())
	f.write("fix.txt", "review fix\n")
	f.commit("review fix")
	f.push()
	f.now = f.now.Add(time.Hour)
	record()
	if got := strings.Join(f.prov.requested, ","); got != "kevin" {
		t.Errorf("requested = %q, want the dropped approver", got)
	}
}
