package refinery

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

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
	approvals  map[string]time.Time
	requested  []string
}

func (p *coverageProvider) CurrentHeadSHA(int) (string, error) { return p.head(), nil }
func (p *coverageProvider) BaseBranch(int) (string, error)     { return "main", nil }
func (p *coverageProvider) ApprovalTimes(int) (map[string]time.Time, error) {
	return p.approvals, nil
}
func (p *coverageProvider) RequestReview(_ int, users []string) error {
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
		head:      func() string { return f.git(work, "rev-parse", "feature") },
		approvals: map[string]time.Time{},
	}
	f.store = &memHandoffStore{}
	f.gate = &ApprovalCoverage{
		Provider: f.prov,
		Git:      gitpkg.NewGit(clone),
		Store:    f.store,
		Approver: "Kevin",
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
	f.now = f.now.Add(time.Hour)
	f.prov.approvals["kevin"] = f.now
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
	// The review's commit_id plays no part, wherever GitHub has moved it.
	f.refused("auto-save reverts the fix", "re-requested review from Kevin")
	if len(f.prov.requested) != 1 {
		t.Errorf("requested = %v, want one re-request", f.prov.requested)
	}
	// The old approval stays dead; only one submitted after the new record counts.
	f.refused("submitted after the review handoff")
	if len(f.prov.requested) != 1 {
		t.Errorf("requested = %v, want no repeat while waiting", f.prov.requested)
	}
	f.now = f.now.Add(time.Hour)
	f.prov.approvals["kevin"] = f.now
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
	f.refused("own diff changed")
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
			f.refused("own diff changed")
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
	f.refused("Merge branch 'side'")
}

func TestApprovalCoverage_ApprovalBeforeHandoffDoesNotCount(t *testing.T) {
	f := newCoverageFixture(t)
	f.prov.approvals["kevin"] = f.now.Add(-time.Hour)
	f.refused("no record")
	f.refused("submitted after the review handoff")
}

func TestApprovalCoverage_CountGate(t *testing.T) {
	f := newCoverageFixture(t)
	f.gate.Approver, f.gate.MinApprovals = "", 2
	f.refused("no record")
	f.now = f.now.Add(time.Hour)
	f.prov.approvals["a"] = f.now
	f.prov.approvals["b"] = f.now.Add(-2 * time.Hour)
	f.refused("1 of 2")
	f.prov.approvals["b"] = f.now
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
