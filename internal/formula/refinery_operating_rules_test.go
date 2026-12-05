package formula

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
)

func refineryStepDescription(t *testing.T, id string) string {
	t.Helper()
	data, err := formulasFS.ReadFile("formulas/mol-refinery-patrol.formula.toml")
	if err != nil {
		t.Fatalf("reading refinery formula: %v", err)
	}
	f, err := Parse(data)
	if err != nil {
		t.Fatalf("parsing refinery formula: %v", err)
	}
	for _, step := range f.Steps {
		if step.ID == id {
			return step.Description
		}
	}
	t.Fatalf("step %q not found", id)
	return ""
}

// Unbounded full-suite runs load the host enough to slow the shared beads server.
func TestRefineryPatrolBoundsFullSuiteTestRuns(t *testing.T) {
	desc := refineryStepDescription(t, "run-tests")
	for _, want := range []string{
		"go test -p 2 ./...",
		"one package at a time",
		"Never run more than one full test suite at once",
	} {
		if !strings.Contains(desc, want) {
			t.Errorf("run-tests step missing %q", want)
		}
	}
}

// A tmux session survives handoffs, so its age says nothing about how long the
// agent now running in it has been working. The documented commands run here
// against a session created long ago whose pane holds a just-started process.
func TestRefineryPatrolDoesNotAskFreshAgentInOldSessionToHandOff(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs sh and ps")
	}
	_, block, found := strings.Cut(refineryStepDescription(t, "context-check"), "**Agent age**")
	if found {
		_, block, found = strings.Cut(block, "```bash\n")
	}
	if found {
		block, _, found = strings.Cut(block, "```")
	}
	lines := strings.Split(strings.TrimSpace(block), "\n")
	if !found || len(lines) != 2 {
		t.Fatalf("context-check needs a two-command agent age block, got %q", block)
	}

	agent := exec.Command("sleep", "60")
	if err := agent.Start(); err != nil {
		t.Fatalf("starting stand-in agent: %v", err)
	}
	t.Cleanup(func() {
		_ = agent.Process.Kill()
		_ = agent.Wait()
	})

	bin := t.TempDir()
	fakeTmux := fmt.Sprintf("#!/bin/sh\ncase \"$*\" in\n*pane_pid*) echo %d ;;\n*session_created*) echo 0 ;;\n*) exit 1 ;;\nesac\n", agent.Process.Pid)
	if err := os.WriteFile(filepath.Join(bin, "tmux"), []byte(fakeTmux), 0o755); err != nil {
		t.Fatalf("writing fake tmux: %v", err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	run := func(script string) string {
		out, err := exec.Command("sh", "-c", script).Output()
		if err != nil {
			t.Fatalf("running %q: %v", script, err)
		}
		return strings.TrimSpace(string(out))
	}
	pid := run(lines[0])
	age := run(strings.Replace(lines[1], "<that PID>", pid, 1))

	// A fresh process reads as minutes:seconds, with no hours or days field.
	if !regexp.MustCompile(`^00:[0-5]\d$`).MatchString(age) {
		t.Errorf("agent age = %q, want under a minute", age)
	}

	for _, id := range []string{"context-check", "burn-or-loop"} {
		desc := refineryStepDescription(t, id)
		for _, stale := range []string{"session_created", "session < 8h", "session ≥ 8h", "Session age"} {
			if strings.Contains(desc, stale) {
				t.Errorf("%s step still measures the tmux session: %q", id, stale)
			}
		}
	}
}

// The mayor may be hooking a fix bead of their own, so the patrol gets an answer
// before it dispatches a second one.
func TestRefineryPatrolAsksBeforeReviewFixDispatch(t *testing.T) {
	desc := refineryStepDescription(t, "merge-push")
	ask := strings.Index(desc, "Ask the mayor before dispatching")
	dispatch := strings.Index(desc, "{{ cmd }} refinery pr dispatch-review-fix $PR --mr $MR\nDISPATCH_RC")
	if ask < 0 || dispatch < 0 {
		t.Fatalf("ask-first rule (at %d) and dispatch call (at %d) must both be present", ask, dispatch)
	}
	if ask > dispatch {
		t.Error("the ask-first rule must come before the dispatch call")
	}
	rule := desc[ask:dispatch]
	for _, want := range []string{
		"Wait for the answer",
		"Silence is not a yes",
		"a nudge can sit unsent",
	} {
		if !strings.Contains(rule, want) {
			t.Errorf("ask-first rule missing %q", want)
		}
	}
}
