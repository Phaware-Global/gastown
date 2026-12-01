package formula

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

const patrolDirPlaceholder = "<PATROL_DIR printed by list-open-prs>"

var patrolBashBlock = regexp.MustCompile("(?s)```bash\n(.*?)```")

func patrolBlocks(t *testing.T) map[string][]string {
	t.Helper()
	content, err := GetEmbeddedFormulaContent("mol-pr-feedback-patrol")
	if err != nil {
		t.Fatal(err)
	}
	f, err := Parse(content)
	if err != nil {
		t.Fatal(err)
	}
	blocks := map[string][]string{}
	for _, step := range f.Steps {
		for _, m := range patrolBashBlock.FindAllStringSubmatch(step.Description, -1) {
			blocks[step.ID] = append(blocks[step.ID], m[1])
		}
	}
	return blocks
}

func TestPRFeedbackPatrolUsesNoSharedTempFiles(t *testing.T) {
	fileRef := regexp.MustCompile(`\S*(open-prs(-filtered)?\.json|prs-needs-review-response\.json|prs-ci-failing\.json|patrol-findings\.txt)`)
	for step, blocks := range patrolBlocks(t) {
		for _, block := range blocks {
			for _, ref := range fileRef.FindAllString(block, -1) {
				if !strings.HasPrefix(ref, `"$PATROL_DIR/`) {
					t.Errorf("step %s: %s is outside the cycle directory", step, ref)
				}
			}
			// A block runs in its own shell, so it must set the variable itself.
			if strings.Contains(block, "$PATROL_DIR") && !strings.Contains(block, "PATROL_DIR=") {
				t.Errorf("step %s: block uses PATROL_DIR without assigning it:\n%s", step, block)
			}
		}
	}
}

// Two rigs' cycles run interleaved on one host, sharing TMPDIR. Each step block
// runs in a fresh shell, with the path carried over as the formula instructs.
func TestPRFeedbackPatrolCyclesAreIsolated(t *testing.T) {
	for _, tool := range []string{"bash", "jq"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not available", tool)
		}
	}
	blocks := patrolBlocks(t)
	tmp := t.TempDir()
	bin := t.TempDir()
	gh := `#!/bin/sh
case "$*" in
  "pr list"*) printf '[{"number":1,"title":"title-of-%s","url":"u","reviewDecision":"CHANGES_REQUESTED","statusCheckRollup":[{"state":"FAILURE","name":"ci"}],"isDraft":false,"isCrossRepository":false}]' "$RIG" ;;
  *graphql*) echo '{"data":{"viewer":{"login":"patrol"},"repository":{"pullRequest":{"author":{"login":"erin"},"reviewThreads":{"nodes":[]}}}}}' ;;
  *pulls/1/reviews*) echo '[{"state":"CHANGES_REQUESTED","author_association":"MEMBER","user":{"login":"alice"},"html_url":"u","submitted_at":"2026-01-01T00:00:00Z","body":"fix it"}]' ;;
  *) echo '[{"number":1,"author_association":"MEMBER","head":{"repo":{"full_name":"acme/app"}},"base":{"repo":{"full_name":"acme/app"}}}]' ;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(gh), 0o755); err != nil {
		t.Fatal(err)
	}
	env := func(rig string) []string {
		return append(os.Environ(), "RIG="+rig, "TMPDIR="+tmp,
			"PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	}
	run := func(rig, dir, block string) (string, error) {
		script := strings.NewReplacer(
			patrolDirPlaceholder, dir,
			"{{repo}}", "acme/"+rig,
			"{{base_branch}}", "main",
			"{{exclude_drafts}}", "true",
		).Replace(block)
		cmd := exec.Command("bash", "-c", script)
		cmd.Env = env(rig)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	mustRun := func(rig, dir, block string) string {
		t.Helper()
		out, err := run(rig, dir, block)
		if err != nil {
			t.Fatalf("rig %s: %v\n%s\n%s", rig, err, out, block)
		}
		return out
	}

	rigs := []string{"alpha", "bravo"}
	dirs := map[string]string{}
	for _, rig := range rigs {
		out := mustRun(rig, "", blocks["list-open-prs"][0])
		_, dir, ok := strings.Cut(strings.TrimSpace(out), "PATROL_DIR=")
		if !ok {
			t.Fatalf("list-open-prs did not print PATROL_DIR: %q", out)
		}
		dirs[rig] = dir
	}
	if dirs["alpha"] == dirs["bravo"] {
		t.Fatalf("both rigs got %s", dirs["alpha"])
	}

	// Interleave: every block runs for both rigs before the next block starts.
	rest := append([]string{}, blocks["list-open-prs"][1:]...)
	rest = append(rest, blocks["check-review-status"]...)
	rest = append(rest, blocks["check-ci-status"]...)
	for _, block := range rest {
		for _, rig := range rigs {
			mustRun(rig, dirs[rig], block)
		}
	}

	for _, rig := range rigs {
		findings, err := os.ReadFile(filepath.Join(dirs[rig], "patrol-findings.txt"))
		if err != nil {
			t.Fatal(err)
		}
		got := string(findings)
		if strings.Count(got, "title-of-"+rig) != 2 || strings.Count(got, "\n") != 2 {
			t.Errorf("rig %s findings should hold only its own two lines:\n%s", rig, got)
		}
	}

	var cleanup string
	for _, block := range blocks["loop-or-exit"] {
		if strings.Contains(block, "rmdir") {
			cleanup = block
		}
	}
	if cleanup == "" {
		t.Fatal("loop-or-exit has no cleanup block")
	}
	if out, err := run("alpha", patrolDirPlaceholder, cleanup); err == nil {
		t.Errorf("block ran without a real PATROL_DIR: %s", out)
	}
	mustRun("alpha", dirs["alpha"], cleanup)
	if _, err := os.Stat(dirs["alpha"]); !os.IsNotExist(err) {
		t.Errorf("alpha directory not removed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dirs["bravo"], "patrol-findings.txt")); err != nil {
		t.Errorf("alpha cleanup touched bravo's files: %v", err)
	}
}
