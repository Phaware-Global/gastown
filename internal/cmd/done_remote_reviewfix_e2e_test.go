package cmd

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/steveyegge/gastown/internal/polecat"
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
		then     string // what a second gt done follows: "replay" or "merge"
		alter    func(*reviewDispatch)
		toast    string // the bead also dispatched to polecat toast: "before" or "after" this one
	}{
		{name: "another polecat's PR branch", prBranch: anothers},
		{name: "replay after the publish", prBranch: anothers, then: "replay"},
		{name: "retry after the PR merged", prBranch: anothers, then: "merge"},
		{name: "retry after the PR merged, detached host worktree", prBranch: anothers, detached: true, then: "merge"},
		{name: "own PR branch, detached host worktree", prBranch: own, detached: true},
		{name: "another polecat's PR branch, detached host worktree", prBranch: anothers, detached: true},
		{name: "work beside the PR head", prBranch: anothers, beside: true, want: "not a fast-forward"},
		{name: "another polecat's review-fix bead", prBranch: anothers, assignee: "testrig/polecats/other", want: "is assigned to"},
		{name: "review_pr edited to another PR", prBranch: anothers, beadPR: 9, beadRef: victim, want: "dispatch record"},
		{name: "review_branch edited to another branch", prBranch: anothers, beadRef: victim},
		{name: "a review_pr no one dispatched", prBranch: anothers, noRecord: true, beadPR: 9, beadRef: victim, want: "recorded no review-fix dispatch"},
		{name: "a bead re-dispatched to another polecat", prBranch: anothers, toast: "after", want: "recorded no review-fix dispatch"},
		{name: "a bead re-dispatched from another polecat", prBranch: anothers, toast: "before"},
		{name: "an expired record", prBranch: anothers, alter: func(r *reviewDispatch) { r.Issued = r.Issued.Add(-reviewDispatchTTL - time.Minute) }, want: "expired"},
		{name: "a PR head that moved since the dispatch", prBranch: anothers, alter: func(r *reviewDispatch) { r.Head = strings.Repeat("0", 40) }, want: "moved from"},
		{name: "another polecat's record", prBranch: anothers, alter: func(r *reviewDispatch) { r.Polecat = "testrig/other" }, want: "was issued for"},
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
				stubReviewPRHead(t, prHead)
				dispatch := func(name string) {
					if err := recordReviewDispatch(town, "testrig/polecats/"+name, bead, 7, tt.prBranch); err != nil {
						t.Fatalf("record dispatch: %v", err)
					}
				}
				if tt.toast == "before" {
					dispatch("toast")
				}
				dispatch("sandbox")
				if tt.toast == "after" {
					dispatch("toast")
				}
				if tt.toast != "" {
					// Only the polecat dispatched last holds a grant.
					holder, revoked := "sandbox", "toast"
					if tt.toast == "after" {
						holder, revoked = "toast", "sandbox"
					}
					if rec, err := readReviewDispatch(town, "testrig", holder); err != nil || rec == nil {
						t.Errorf("%s has no record (err %v)", holder, err)
					}
					if rec, err := readReviewDispatch(town, "testrig", revoked); err != nil || rec != nil {
						t.Errorf("%s still holds %+v (err %v)", revoked, rec, err)
					}
				}
				if tt.alter != nil {
					rec, err := readReviewDispatch(town, "testrig", "sandbox")
					if err != nil {
						t.Fatal(err)
					}
					tt.alter(rec)
					data, err := json.Marshal(rec)
					if err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(polecat.ReviewDispatchPath(rigPath, "sandbox"), data, 0o600); err != nil {
						t.Fatal(err)
					}
				}
			}
			beadPR, beadRef := tt.beadPR, tt.beadRef
			if beadPR == 0 {
				beadPR = 7
			}
			if beadRef == "" {
				beadRef = tt.prBranch
			}
			stubs := stubReviewFixTools(t, assignee, beadPR, beadRef, map[string]string{
				"7": prHeadJSON(tt.prBranch, prHead),
				"9": prHeadJSON(victim, mainSHA),
			})

			done := func() (string, error) {
				var doneErr error
				var warnings string
				output := captureStdout(t, func() {
					warnings = captureStderr(t, func() { doneErr = runDoneForTest(t, "gt-abc12") })
				})
				return output + warnings, doneErr
			}
			output, doneErr := done()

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

			write := func(name, body string) {
				if err := os.WriteFile(filepath.Join(stubs, name), []byte(body), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			switch tt.then {
			case "replay": // the polecat pushes more and completes the bead again
				write("pr-7.json", prHeadJSON(tt.prBranch, tip))
				gitOut(t, worktree, "checkout", "-q", "-B", "worker", tip)
				commitFile(t, worktree, "more.txt", "fix: not dispatched")
				gitOut(t, worktree, "update-ref", "refs/remote-work/"+own, "HEAD")
				gitOut(t, worktree, "checkout", "-q", own)
				output, _ = done()
				if now := gitOut(t, worktree, "ls-remote", "origin", "refs/heads/"+tt.prBranch); !strings.HasPrefix(now, tip) {
					t.Errorf("a replay moved the PR branch: %s", now)
				}
				if !strings.Contains(output, "recorded no review-fix dispatch") {
					t.Errorf("replay not refused:\n%s", output)
				}
			case "merge": // merged and its branch deleted before the polecat retries
				write("pr-7.json", strings.Replace(prHeadJSON(tt.prBranch, tip), "OPEN", "MERGED", 1))
				write("list.json", "[]")
				gitOut(t, worktree, "push", "-q", "origin", "--delete", tt.prBranch)
				if tt.detached {
					gitOut(t, worktree, "checkout", "-q", "--detach")
				}
				output, doneErr = done()
				if doneErr != nil || strings.Contains(output, "cannot publish") || strings.Contains(output, "dispatcher intervention") {
					t.Errorf("retry after the merge did not complete (err %v):\n%s", doneErr, output)
				}
				if !strings.Contains(output, "completing against existing PR #7") {
					t.Errorf("not completed against the PR:\n%s", output)
				}
				if now := gitOut(t, worktree, "ls-remote", "origin", "refs/heads/"+tt.prBranch); now != "" {
					t.Errorf("the retry brought the merged branch back: %s", now)
				}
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
func stubReviewFixTools(t *testing.T, assignee string, reviewPR int, reviewBranch string, heads map[string]string) string {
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
		"list.json": `[{"number":7}]`,
		"gh": `#!/bin/sh
case " $* " in
  *headRefOid*) cat "${0%/*}/pr-$3.json" ;;
  *" pr list "*) cat "${0%/*}/list.json" ;;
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
	return dir
}
