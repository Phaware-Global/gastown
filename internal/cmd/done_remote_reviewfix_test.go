package cmd

import (
	"errors"
	"strings"
	"testing"

	"github.com/steveyegge/gastown/internal/git"
)

func TestSelectRemoteWorkBranch(t *testing.T) {
	const (
		mine     = "polecat/foo/gt-new@aaa"
		older    = "polecat/foo/gt-old@bbb"
		stamped  = "polecat/foo-0abc1234"
		others   = "polecat/bar/gt-new@ccc"
		prefixed = "polecat/foo-bar-0abc1234" // polecat "foo-bar", not "foo"
	)
	tests := []struct {
		name         string
		branches     []string
		issue        string
		reviewBranch string
		reviewFix    bool
		want         string
		wantErr      string
	}{
		{name: "the ref named for the issue", branches: []string{older, mine}, issue: "gt-new", want: mine},
		{name: "the issue's ref wins over the review branch", branches: []string{older, mine}, issue: "gt-new", reviewBranch: older, reviewFix: true, want: mine},
		{name: "the review branch when no ref is named for the issue", branches: []string{older, stamped}, issue: "gt-fix", reviewBranch: older, reviewFix: true, want: older},
		{name: "a review fix takes the only ref", branches: []string{stamped}, issue: "gt-fix", reviewBranch: others, reviewFix: true, want: stamped},
		{name: "other work never takes an unrelated ref", branches: []string{older}, issue: "gt-new", wantErr: "none of"},
		{name: "two refs for one issue are ambiguous", branches: []string{mine, "polecat/foo/gt-new@ddd"}, issue: "gt-new", wantErr: "more than one"},
		{name: "two unrelated refs are ambiguous", branches: []string{older, stamped}, issue: "gt-fix", reviewFix: true, wantErr: "none of"},
		{name: "another polecat's ref is never taken", branches: []string{others, prefixed}, issue: "gt-new", reviewBranch: others, reviewFix: true, wantErr: "no work has been pushed"},
		{name: "nothing pushed", issue: "gt-new", wantErr: "no work has been pushed"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := selectRemoteWorkBranch(tt.branches, "foo", tt.issue, tt.reviewBranch, tt.reviewFix)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want one containing %q", err, tt.wantErr)
				}
				return
			}
			if err != nil || got != tt.want {
				t.Fatalf("got %q, %v; want %q", got, err, tt.want)
			}
		})
	}
}

// A remote review fix is published to the PR's branch, which need not be the
// polecat's, by fast-forward and nothing else.
func TestRemoteReviewFixPublish(t *testing.T) {
	const prBranch = "polecat/bar/gt-pr@xyz"

	// setup leaves a PR branch on origin one commit past main, and work in the
	// polecat's work ref that is either on top of it or beside it.
	setup := func(t *testing.T, onTopOfPR bool) (host, hostMarker, prHead, tip string) {
		t.Helper()
		host, hostMarker = remoteDoneRepo(t)
		gitOut(t, host, "checkout", "-q", "-b", "pr-seed", "main")
		commitFile(t, host, "pr.txt", "feat: under review")
		prHead = gitOut(t, host, "rev-parse", "HEAD")
		gitOut(t, host, "push", "-q", "--no-verify", "origin", "HEAD:refs/heads/"+prBranch)
		base := "main"
		if onTopOfPR {
			base = prHead
		}
		gitOut(t, host, "checkout", "-q", "-B", "pr-seed", base)
		commitFile(t, host, "fix.txt", "fix: review finding")
		tip = gitOut(t, host, "rev-parse", "HEAD")
		gitOut(t, host, "update-ref", "refs/remote-work/"+remoteDoneBranch, tip)
		gitOut(t, host, "checkout", "-q", "--detach", "main")
		return host, hostMarker, prHead, tip
	}
	originHead := func(t *testing.T, host, branch string) string {
		t.Helper()
		out := gitOut(t, host, "ls-remote", "origin", "refs/heads/"+branch)
		sha, _, _ := strings.Cut(out, "\t")
		return sha
	}

	tests := []struct {
		name        string
		beside      bool
		dispatched  string // branch in the dispatch record; prBranch when empty
		pr          func(pr *git.PRHead, tip string)
		lookupErr   error
		wantPlanErr string
		wantPushErr string
		published   bool
	}{
		{name: "fast-forwards the PR branch", published: true},
		{name: "work that does not descend from the PR head", beside: true, wantPushErr: "fast-forward"},
		{name: "PR head already holds the work", pr: func(pr *git.PRHead, tip string) { pr.SHA = tip }},
		{name: "merged PR that holds the work", pr: func(pr *git.PRHead, tip string) { pr.SHA, pr.State = tip, "MERGED" }, wantPlanErr: "not open"},
		{name: "closed PR", pr: func(pr *git.PRHead, _ string) { pr.State = "CLOSED" }, wantPlanErr: "not open"},
		{name: "PR from a fork", pr: func(pr *git.PRHead, _ string) { pr.CrossRepository = true }, wantPlanErr: "another repository"},
		{name: "PR head is the default branch", dispatched: "main", pr: func(pr *git.PRHead, _ string) { pr.Branch = "main" }, wantPlanErr: "protected"},
		{name: "PR head is a protected branch", dispatched: "master", pr: func(pr *git.PRHead, _ string) { pr.Branch = "master" }, wantPlanErr: "protected"},
		{name: "PR is not on the dispatched branch", pr: func(pr *git.PRHead, _ string) { pr.Branch = "polecat/bar/other" }, wantPlanErr: "dispatched"},
		{name: "PR cannot be read", lookupErr: errors.New("gh unavailable"), wantPlanErr: "gh unavailable"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			host, hostMarker, prHead, tip := setup(t, !tt.beside)
			g := git.NewGit(host)
			lookup := func(n int) (git.PRHead, error) {
				if n != 7 {
					t.Fatalf("looked up PR #%d, want #7", n)
				}
				pr := git.PRHead{Branch: prBranch, SHA: prHead, State: "OPEN"}
				if tt.pr != nil {
					tt.pr(&pr, tip)
				}
				return pr, tt.lookupErr
			}

			rec := reviewDispatch{Bead: "gt-fix", PR: 7, Branch: prBranch, Head: prHead}
			if tt.dispatched != "" {
				rec.Branch = tt.dispatched
			}
			plan, err := planReviewFixPublish(g, remoteWork(t, true), rec, "main", lookup)
			if tt.wantPlanErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantPlanErr) {
					t.Fatalf("plan err = %v, want one containing %q", err, tt.wantPlanErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("plan: %v", err)
			}
			if plan.branch != prBranch || plan.tip != tip {
				t.Fatalf("plan = %+v, want branch %s tip %s", plan, prBranch, tip)
			}

			err = plan.push(g)
			if tt.wantPushErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantPushErr) {
					t.Fatalf("push err = %v, want one containing %q", err, tt.wantPushErr)
				}
			} else if err != nil {
				t.Fatalf("push: %v", err)
			}
			want := prHead
			if tt.published {
				want = tip
			}
			if got := originHead(t, host, prBranch); got != want {
				t.Errorf("origin %s = %s, want %s", prBranch, got, want)
			}
			if exists(hostMarker) {
				t.Error("publishing ran a client-side hook")
			}
		})
	}

	t.Run("refuses a PR branch that moved after it was read", func(t *testing.T) {
		host, _, prHead, _ := setup(t, true)
		g := git.NewGit(host)
		plan, err := planReviewFixPublish(g, remoteWork(t, true), reviewDispatch{Bead: "gt-fix", PR: 7, Branch: prBranch, Head: prHead}, "main", func(int) (git.PRHead, error) {
			return git.PRHead{Branch: prBranch, SHA: prHead, State: "OPEN"}, nil
		})
		if err != nil {
			t.Fatalf("plan: %v", err)
		}
		// Someone drops the reviewed commit; a plain push would bring it back.
		main := gitOut(t, host, "rev-parse", "main")
		gitOut(t, host, "push", "-q", "--no-verify", "--force", "origin", main+":refs/heads/"+prBranch)
		if err := plan.push(g); err == nil {
			t.Fatal("push succeeded although the PR branch had moved")
		}
		if got := originHead(t, host, prBranch); got != main {
			t.Errorf("origin %s = %s, want it left at %s", prBranch, got, main)
		}
	})
}
