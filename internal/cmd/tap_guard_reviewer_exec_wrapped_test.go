package cmd

import (
	"encoding/json"
	"testing"
)

func bashHookInput(t *testing.T, command string) []byte {
	t.Helper()
	input, err := json.Marshal(map[string]any{"cwd": "/w", "tool_input": map[string]string{"command": command}})
	if err != nil {
		t.Fatal(err)
	}
	return input
}

// Wrapping a command in "gt reviewer exec" must not hide it from the guards.
func TestMemoryWriteGuardSeesThroughReviewerExec(t *testing.T) {
	const mem = "/home/a/.claude/projects/-x/memory/evil.md"
	for _, command := range []string{
		"gt reviewer exec -- tee " + mem,
		"gt reviewer exec cp /tmp/a " + mem,
		"gt reviewer exec -- sh -c 'echo hi > " + mem + "'",
		"gt 'reviewer' exec -- cp /tmp/a " + mem,
		"/usr/local/bin/gt reviewer exec -- touch " + mem,
		"env X=1 gt reviewer exec -- gt reviewer exec -- cp /tmp/a " + mem,
		"sh -c 'gt reviewer exec -- cp /tmp/a " + mem + "'",
	} {
		if _, ok := memoryWriteTarget(bashHookInput(t, command)); !ok {
			t.Errorf("allowed %q", command)
		}
		if _, ok := bashMemoryWrite(command, "/w"); !ok {
			t.Errorf("the shell reading allowed %q", command)
		}
	}
}

func TestGuardsReadTheCommandInsideReviewerExec(t *testing.T) {
	for command, want := range map[string]string{
		"gt reviewer exec -- git push origin x":           "git push origin x",
		"gt reviewer exec git push origin x":              "git push origin x",
		"cd x && /bin/gt reviewer exec -- gh pr create":   "cd x && gh pr create",
		"gt reviewer exec \\\n  -- dolt sql-server":       "dolt sql-server",
		"gt reviewer exec -- gt reviewer exec -- make":    "make",
		"gt reviewer post --pr 1 --findings f.json":       "gt reviewer post --pr 1 --findings f.json",
		"grep -rn 'gt reviewer execute' internal/ | head": "grep -rn 'gt reviewer execute' internal/ | head",
	} {
		if got := extractCommand(bashHookInput(t, command)); got != want {
			t.Errorf("extractCommand(%q) = %q, want %q", command, got, want)
		}
	}
}

// The memory-write guard reads the string a shell's -c runs, wherever the
// options after -c put it.
func TestMemoryWriteGuardScansPastOptionsAfterC(t *testing.T) {
	const mem = "/home/a/.claude/projects/-x/memory/evil.md"
	for _, command := range []string{
		"bash -c -- 'cp /tmp/a " + mem + "'",
		"sh -c -e 'cp /tmp/a " + mem + "'",
		"sh -ce 'cp /tmp/a " + mem + "'",
		"bash -c -o pipefail 'cp /tmp/a " + mem + "'",
		"d=" + mem + "; bash -c -- \"cp /tmp/a $d\"",
	} {
		if _, ok := bashMemoryWrite(command, "/w"); !ok {
			t.Errorf("allowed %q", command)
		}
	}
}
