package cmd

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// gt done for a remote review-fix polecat publishes to the PR branch, whether
// that is its own branch or another's, with the host worktree on its branch or
// detached.
func TestDoneRemoteReviewFix(t *testing.T) {
	const own = "polecat/sandbox/gt-abc12@aaa"
	const anothers = "polecat/other/gt-pr@bbb"

	tests := []struct {
		name     string
		prBranch string
		detached bool
		beside   bool   // the work does not descend from the PR head
		assignee string // of the review-fix bead; the polecat itself when empty
		want     string // refusal expected in the output
	}{
		{name: "another polecat's PR branch", prBranch: anothers},
		{name: "own PR branch, detached host worktree", prBranch: own, detached: true},
		{name: "another polecat's PR branch, detached host worktree", prBranch: anothers, detached: true},
		{name: "work beside the PR head", prBranch: anothers, beside: true, want: "not a fast-forward"},
		{name: "another polecat's review-fix bead", prBranch: anothers, assignee: "testrig/polecats/other", want: "is assigned to"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setupMergeRequestTown(t, own, "sandbox", false)
			worktree, err := os.Getwd()
			if err != nil {
				t.Fatal(err)
			}
			rigPath := filepath.Dir(filepath.Dir(filepath.Dir(worktree)))
			writeRigSettings(t, rigPath, remoteRigSettings)

			// The PR is one commit past main; the worker's fix is in the work ref.
			if tt.prBranch != own {
				gitOut(t, worktree, "push", "-q", "origin", "--delete", own)
				gitOut(t, worktree, "checkout", "-q", "-B", "pr-seed", "main")
				commitFile(t, worktree, "pr.txt", "feat: under review")
				gitOut(t, worktree, "push", "-q", "origin", "HEAD:refs/heads/"+tt.prBranch)
			}
			prHead := gitOut(t, worktree, "rev-parse", "HEAD")
			base := prHead
			if tt.beside {
				base = "main"
			}
			gitOut(t, worktree, "checkout", "-q", "-B", "worker", base)
			commitFile(t, worktree, "fix.txt", "fix: review finding")
			tip := gitOut(t, worktree, "rev-parse", "HEAD")
			gitOut(t, worktree, "update-ref", "refs/remote-work/"+own, tip)
			// The host worktree stays at the start point.
			gitOut(t, worktree, "checkout", "-q", "-B", own, "main")
			if tt.detached {
				gitOut(t, worktree, "checkout", "-q", "--detach")
			}

			assignee := tt.assignee
			if assignee == "" {
				assignee = "testrig/polecats/sandbox"
			}
			stubReviewFixTools(t, tt.prBranch, prHead, assignee)

			var doneErr error
			var warnings string
			output := captureStdout(t, func() {
				warnings = captureStderr(t, func() { doneErr = runDoneForTest(t, "gt-abc12") })
			})
			output += warnings

			got, _, _ := strings.Cut(gitOut(t, worktree, "ls-remote", "origin", "refs/heads/"+tt.prBranch), "\t")
			if tt.want != "" {
				if got != prHead {
					t.Errorf("PR branch = %s, want it left at %s", got, prHead)
				}
				if !strings.Contains(output, tt.want) {
					t.Errorf("output does not mention %q (err %v):\n%s", tt.want, doneErr, output)
				}
				return
			}
			if doneErr != nil {
				t.Fatalf("gt done: %v\n%s", doneErr, output)
			}
			if got != tip {
				t.Errorf("PR branch = %s, want the fix %s\n%s", got, tip, output)
			}
			if tt.prBranch != own && gitOut(t, worktree, "ls-remote", "origin", "refs/heads/"+own) != "" {
				t.Error("the polecat's own branch was published as well")
			}
			if !strings.Contains(output, "completing against existing PR #7") {
				t.Errorf("not completed against the PR:\n%s", output)
			}
		})
	}
}

// stubReviewFixTools puts a bd that reports a review-fix bead for PR #7, and a
// gh that reports that PR, ahead of the others on PATH.
func stubReviewFixTools(t *testing.T, prBranch, prHead, assignee string) {
	t.Helper()
	dir := t.TempDir()
	issue := fmt.Sprintf(`[{"id":"gt-abc12","title":"work","status":"open","priority":2,"issue_type":"task",`+
		`"assignee":"%s","description":"no_merge: true\nreview_pr: 7\nreview_branch: %s"}]`, assignee, prBranch)
	head := fmt.Sprintf(`{"headRefName":"%s","headRefOid":"%s","state":"OPEN","isCrossRepository":false}`, prBranch, prHead)
	files := map[string]string{
		"issue.json": issue,
		"head.json":  head,
		"bd": `#!/bin/sh
case " $* " in
  *" show "*) cat "${0%/*}/issue.json" ;;
  *" version "*) echo "bd version 1.1.0" ;;
  *) echo '[]' ;;
esac
`,
		"gh": `#!/bin/sh
case " $* " in
  *isCrossRepository*) cat "${0%/*}/head.json" ;;
  *" pr list "*) echo '[{"number":7}]' ;;
  *) exit 1 ;;
esac
`,
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}
