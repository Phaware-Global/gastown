package cmd

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/steveyegge/gastown/internal/reviewer"
)

// stubReviewerPasses points the pass gate at a temp dir with a fixed set of
// enabled perspectives.
func stubReviewerPasses(t *testing.T, names ...string) string {
	t.Helper()
	dir := t.TempDir()
	prevNames, prevDir := reviewerEnabledPerspectives, reviewerPassDir
	reviewerEnabledPerspectives = func() ([]string, error) { return names, nil }
	reviewerPassDir = dir
	t.Cleanup(func() { reviewerEnabledPerspectives, reviewerPassDir = prevNames, prevDir })
	return dir
}

func runStubPass(t *testing.T, dir, name, sha, answer string) {
	t.Helper()
	spec := reviewer.PassSpec{Perspective: name, PR: 7, SHA: sha, Round: 1, Prompt: "p"}
	pass, err := reviewer.RunPass(context.Background(), dir, spec, func(context.Context, string) (string, error) {
		time.Sleep(time.Millisecond)
		return answer, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := pass.Write(dir); err != nil {
		t.Fatal(err)
	}
}

func TestGateReviewPost(t *testing.T) {
	const sha = "0123456789abcdef"
	const answer = `{"perspective":"security","verdict":"one issue","findings":[{"path":"a.go","line":3,"priority":"high","title":"t","body":"b"}]}`

	tests := []struct {
		name    string
		tamper  func(t *testing.T, dir string, fs *reviewer.Findings)
		shaFlag string
		wantErr string
	}{
		{name: "consolidated payload posts"},
		{name: "invented finding", tamper: func(_ *testing.T, _ string, fs *reviewer.Findings) {
			fs.Findings = append(fs.Findings, reviewer.Finding{Path: "b.go", Line: 1, Priority: "low", Title: "x"})
		}, wantErr: "no raw source"},
		{name: "finding citing a raw id that does not exist", tamper: func(_ *testing.T, _ string, fs *reviewer.Findings) {
			fs.Findings[0].Sources = []string{"security:2"}
		}, wantErr: "no raw source"},
		{name: "finding silently removed", tamper: func(_ *testing.T, _ string, fs *reviewer.Findings) {
			fs.Findings = nil
		}, wantErr: "is not what"},
		{name: "downgraded priority", tamper: func(_ *testing.T, _ string, fs *reviewer.Findings) {
			fs.Findings[0].Priority = "low"
		}, wantErr: "is not what"},
		{name: "missing receipt", tamper: func(t *testing.T, dir string, _ *reviewer.Findings) {
			if err := os.Remove(filepath.Join(dir, "receipt-security.json")); err != nil {
				t.Fatal(err)
			}
		}, wantErr: "no receipt"},
		{name: "result edited after consolidate", tamper: func(t *testing.T, dir string, _ *reviewer.Findings) {
			if err := os.WriteFile(filepath.Join(dir, "perspective-security.json"), []byte(`{}`), 0o600); err != nil {
				t.Fatal(err)
			}
		}, wantErr: "result hash mismatch"},
		{name: "no reviewed_sha", tamper: func(_ *testing.T, _ string, fs *reviewer.Findings) {
			fs.ReviewedSHA = ""
		}, wantErr: "no reviewed_sha"},
		{name: "other --sha", shaFlag: "fedcba9876543210", wantErr: "differs"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := stubReviewerPasses(t, "security")
			runStubPass(t, dir, "security", sha, answer)
			supplied, err := consolidateVerifiedPasses(7, sha, "", &reviewer.Edits{})
			if err != nil {
				t.Fatal(err)
			}
			if tc.tamper != nil {
				tc.tamper(t, dir, supplied)
			}
			got, err := gateReviewPost(7, tc.shaFlag, supplied)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(got.SummaryBody(sha), "pass finished ") {
					t.Errorf("body lacks the pass end time:\n%s", got.SummaryBody(sha))
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want containing %q", err, tc.wantErr)
			}
		})
	}
}

// post re-applies consolidate's base override rules to the payload it rebuilds.
func TestGateReviewPostBaseOverride(t *testing.T) {
	const derived, later = "aaaaaaaaaaaa", "bbbbbbbbbbbb"
	tests := []struct {
		name, base, reason, wantErr string
	}{
		{name: "override with its reason posts", base: later, reason: "stacked on another branch"},
		{name: "override without a reason", base: later, wantErr: "--base-reason"},
		{name: "reason without an override", reason: "r", wantErr: "--base-sha"},
		{name: "reason for the derived base", base: derived, reason: "r", wantErr: "override is not one"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := stubConsolidateInputs(t, derived, "security")
			runResultPass(t, dir, reviewer.PerspectiveResult{Perspective: "security", Verdict: "ok"})
			supplied, err := consolidateVerifiedPasses(7, consolidateTestSHA, "",
				&reviewer.Edits{BaseSHA: tc.base, BaseReason: tc.reason})
			if err != nil {
				t.Fatal(err)
			}
			if supplied.Edits == nil {
				supplied.Edits = &reviewer.Edits{BaseSHA: tc.base, BaseReason: tc.reason}
			}
			got, err := gateReviewPost(7, "", supplied)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want containing %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(got.SummaryBody(consolidateTestSHA), tc.reason) {
				t.Errorf("body lacks the reason:\n%s", got.SummaryBody(consolidateTestSHA))
			}
		})
	}
}

func TestReviewerPassSettingsKeepsOnlyGuards(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GT_HOME", "")
	got, err := reviewerPassSettings("myrig")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got), "PreToolUse") || strings.Contains(string(got), "SessionStart") {
		t.Errorf("settings = %s", got)
	}
}

func TestClaudePassArgsReplacesSuppliedConfig(t *testing.T) {
	got := claudePassArgs([]string{
		"--dangerously-skip-permissions",
		"--settings", "/role.json", "--settings=/role2.json",
		"--setting-sources", "project", "--setting-sources=local",
		"--mcp-config", "/a.json", "/b.json", "--mcp-config=/c.json",
		"--strict-mcp-config",
		"--model", "opus",
		"--", "--settings", "/late.json",
	}, "/guards.json")
	want := append([]string{"--dangerously-skip-permissions", "--model", "opus"},
		claudePassArgs(nil, "/guards.json")...)
	if !slices.Equal(got, want) {
		t.Errorf("args = %q, want %q", got, want)
	}
}

func TestClaudeAnswer(t *testing.T) {
	if got, err := claudeAnswer([]byte(`{"subtype":"success","result":"ok"}`)); err != nil || got != "ok" {
		t.Fatalf("got %q, %v", got, err)
	}
	for _, bad := range []string{`{"subtype":"error_max_turns"}`, `{"subtype":"success","is_error":true}`, `junk`} {
		if _, err := claudeAnswer([]byte(bad)); err == nil {
			t.Errorf("%s: want error", bad)
		}
	}
}

func TestRunReviewerPassesSiblingCannotReplaceResults(t *testing.T) {
	answer := func(name string) string {
		return `{"perspective":"` + name + `","verdict":"v","findings":[]}`
	}
	dir := t.TempDir()
	forge := func(name string) {
		for _, f := range []string{"perspective-" + name + ".json", "receipt-" + name + ".json"} {
			if err := os.WriteFile(filepath.Join(dir, f), []byte("forged"), 0o644); err != nil {
				t.Error(err)
			}
		}
	}
	securityDone, brokenDone := make(chan struct{}), make(chan struct{})
	invoke := func(_ context.Context, prompt string) (string, error) {
		switch prompt {
		case "security":
			defer close(securityDone)
			return answer("security"), nil
		case "broken":
			defer close(brokenDone)
			return "", errors.New("killed")
		}
		// The last pass still running tampers with its finished siblings.
		<-securityDone
		<-brokenDone
		time.Sleep(50 * time.Millisecond)
		forge("security")
		forge("broken")
		return answer("adversarial"), nil
	}
	var specs []reviewer.PassSpec
	for _, name := range []string{"security", "broken", "adversarial"} {
		specs = append(specs, reviewer.PassSpec{Perspective: name, PR: 7, Prompt: name})
	}
	var out strings.Builder
	if err := runReviewerPasses(context.Background(), &out, dir, specs, invoke); err == nil {
		t.Error("the failed pass was not reported")
	}
	for _, name := range []string{"security", "adversarial"} {
		result, err := os.ReadFile(filepath.Join(dir, "perspective-"+name+".json"))
		if err != nil {
			t.Fatal(err)
		}
		if string(result) != answer(name)+"\n" {
			t.Errorf("%s result = %q", name, result)
		}
		if want := fmt.Sprintf("result sha256 %x", sha256.Sum256(result)); !strings.Contains(out.String(), want) {
			t.Errorf("output is missing %q: %s", want, out.String())
		}
		receipt, err := os.ReadFile(filepath.Join(dir, "receipt-"+name+".json"))
		if err != nil || string(receipt) == "forged" {
			t.Errorf("%s receipt = %q, %v", name, receipt, err)
		}
	}
	for _, f := range []string{"perspective-broken.json", "receipt-broken.json"} {
		if _, err := os.Stat(filepath.Join(dir, f)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s planted for a failed pass survived (err %v)", f, err)
		}
	}
}

func TestReviewerRunRefusesTwoStdinInputs(t *testing.T) {
	pr, prior, extra := reviewerPromptPR, reviewerPromptPriorThreads, reviewerPromptInstructions
	t.Cleanup(func() {
		reviewerPromptPR, reviewerPromptPriorThreads, reviewerPromptInstructions = pr, prior, extra
	})
	reviewerPromptPR, reviewerPromptPriorThreads, reviewerPromptInstructions = 7, "-", "-"
	err := runReviewerRun(reviewerRunCmd, nil)
	if err == nil || !strings.Contains(err.Error(), "cannot both read from stdin") {
		t.Errorf("err = %v", err)
	}
}

func TestGateReviewPostCarried(t *testing.T) {
	repo := t.TempDir()
	t.Chdir(repo)
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false"}, args...)...)
		cmd.Dir = repo
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	commit := func(file, content string) string {
		t.Helper()
		if err := os.WriteFile(filepath.Join(repo, file), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		git("add", file)
		git("commit", "-qm", file)
		return git("rev-parse", "HEAD")
	}
	git("init", "-q", "-b", "main")
	commit("shared.txt", "1\n2\n3\n4\n5\n6\n7\n8\n")
	git("checkout", "-qb", "pr")
	reviewed := commit("shared.txt", "1\n2\n3\n4\n5\n6\nPR\n8\n")

	// head returns the PR head after the given change on top of the reviewed one.
	head := func(name string, change func()) string {
		git("checkout", "-q", "main")
		git("checkout", "-qB", name, reviewed)
		change()
		return git("rev-parse", "HEAD")
	}
	mergeMain := func(file, content string) func() {
		return func() {
			git("checkout", "-q", "main")
			git("reset", "-q", "--hard", git("merge-base", reviewed, "main"))
			commit(file, content)
			git("checkout", "-q", "-")
			git("merge", "-q", "--no-edit", "main")
		}
	}

	tests := []struct {
		name    string
		change  func()
		wantErr string
	}{
		{name: "merge of base touching another file", change: mergeMain("other.txt", "o\n")},
		{name: "merge of base editing the same file without moving the PR's lines",
			change: mergeMain("shared.txt", "ONE\n2\n3\n4\n5\n6\n7\n8\n")},
		{name: "merge of base that moves the PR's lines",
			change: mergeMain("shared.txt", "0\n1\n2\n3\n4\n5\n6\n7\n8\n"), wantErr: "diff changed"},
		{name: "new PR commit", change: func() { commit("extra.txt", "x\n") }, wantErr: "diff changed"},
		{name: "whitespace-only change", change: func() { commit("shared.txt", "1\n2\n3\n4\n5\n6\nPR \n8\n") }, wantErr: "diff changed"},
		{name: "changed binary", change: func() { commit("blob.bin", "\x00\x01") }, wantErr: "diff changed"},
	}
	prevBase := resolveConsolidateBaseSHA
	resolveConsolidateBaseSHA = func(_ int, sha string) string { return git("merge-base", "main", sha) }
	t.Cleanup(func() { resolveConsolidateBaseSHA = prevBase })

	for i, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			newHead := head(fmt.Sprintf("case%d", i), tc.change)
			dir := stubReviewerPasses(t, "security")
			runStubPass(t, dir, "security", reviewed, `{"perspective":"security","verdict":"clean","findings":[]}`)

			if _, err := consolidateVerifiedPasses(7, newHead, "", &reviewer.Edits{}); err == nil {
				t.Fatal("a new head was accepted without --carried-from")
			}
			fs, err := consolidateVerifiedPasses(7, newHead, reviewed, &reviewer.Edits{})
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want containing %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			posted, err := gateReviewPost(7, "", fs)
			if err != nil {
				t.Fatal(err)
			}
			if body := posted.SummaryBody(newHead); !strings.Contains(body, "Carried from:** `"+reviewed+"`") {
				t.Errorf("body does not name the reviewed head:\n%s", body)
			}
		})
	}
}
