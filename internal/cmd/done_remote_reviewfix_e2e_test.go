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
	const victim = "polecat/victim/gt-v@ccc" // the branch of PR #9, never dispatched

	tests := []struct {
		name     string
		prBranch string
		detached bool
		beside   bool   // the work does not descend from the PR head
		assignee string // of the review-fix bead; the polecat itself when empty
		beadPR   int    // review_pr on the bead; 7 when zero
		beadRef  string // review_branch on the bead; prBranch when empty
		noRecord bool   // gt sling recorded no dispatch
		forBead  string // bead the record is for; the completed one when empty
		want     string // refusal expected in the output
	}{
		{name: "another polecat's PR branch", prBranch: anothers},
		{name: "own PR branch, detached host worktree", prBranch: own, detached: true},
		{name: "another polecat's PR branch, detached host worktree", prBranch: anothers, detached: true},
		{name: "work beside the PR head", prBranch: anothers, beside: true, want: "not a fast-forward"},
		{name: "another polecat's review-fix bead", prBranch: anothers, assignee: "testrig/polecats/other", want: "is assigned to"},
		{name: "review_pr edited to another PR", prBranch: anothers, beadPR: 9, beadRef: victim, want: "dispatch record"},
		{name: "review_branch edited to another branch", prBranch: anothers, beadRef: victim},
		{name: "a review_pr no one dispatched", prBranch: anothers, noRecord: true, beadPR: 9, beadRef: victim, want: "recorded no review-fix dispatch"},
		{name: "a dispatch recorded for another bead", prBranch: anothers, forBead: "gt-old99", want: "recorded no review-fix dispatch"},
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
			// PR #9's branch is at main, so the work would fast-forward it.
			mainSHA := gitOut(t, worktree, "rev-parse", "main")
			gitOut(t, worktree, "push", "-q", "origin", "main:refs/heads/"+victim)
			if !tt.noRecord {
				bead := tt.forBead
				if bead == "" {
					bead = "gt-abc12"
				}
				town := filepath.Dir(rigPath)
				if err := recordReviewDispatch(town, "testrig/polecats/sandbox", bead, 7, tt.prBranch); err != nil {
					t.Fatalf("record dispatch: %v", err)
				}
			}
			beadPR, beadRef := tt.beadPR, tt.beadRef
			if beadPR == 0 {
				beadPR = 7
			}
			if beadRef == "" {
				beadRef = tt.prBranch
			}
			stubReviewFixTools(t, assignee, beadPR, beadRef, map[string]string{
				"7": prHeadJSON(tt.prBranch, prHead),
				"9": prHeadJSON(victim, mainSHA),
			})

			var doneErr error
			var warnings string
			output := captureStdout(t, func() {
				warnings = captureStderr(t, func() { doneErr = runDoneForTest(t, "gt-abc12") })
			})
			output += warnings

			got, _, _ := strings.Cut(gitOut(t, worktree, "ls-remote", "origin", "refs/heads/"+tt.prBranch), "\t")
			if now := gitOut(t, worktree, "ls-remote", "origin", "refs/heads/"+victim); !strings.HasPrefix(now, mainSHA) {
				t.Errorf("the host pushed to an undispatched PR's branch: %s", now)
			}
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

func prHeadJSON(branch, sha string) string {
	return fmt.Sprintf(`{"headRefName":"%s","headRefOid":"%s","state":"OPEN","isCrossRepository":false}`, branch, sha)
}

// stubReviewFixTools puts a bd that reports the polecat's bead with the given
// review fields, and a gh that reports the PRs in heads by number, ahead of the
// others on PATH.
func stubReviewFixTools(t *testing.T, assignee string, reviewPR int, reviewBranch string, heads map[string]string) {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{
		"issue.json": fmt.Sprintf(`[{"id":"gt-abc12","title":"work","status":"open","priority":2,"issue_type":"task",`+
			`"assignee":"%s","description":"no_merge: true\nreview_pr: %d\nreview_branch: %s"}]`, assignee, reviewPR, reviewBranch),
		"bd": `#!/bin/sh
case " $* " in
  *" show "*) cat "${0%/*}/issue.json" ;;
  *" version "*) echo "bd version 1.1.0" ;;
  *) echo '[]' ;;
esac
`,
		"gh": `#!/bin/sh
case " $* " in
  *isCrossRepository*) cat "${0%/*}/pr-$3.json" ;;
  *" pr list "*) echo '[{"number":7}]' ;;
  *) exit 1 ;;
esac
`,
	}
	for number, head := range heads {
		files["pr-"+number+".json"] = head
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}
