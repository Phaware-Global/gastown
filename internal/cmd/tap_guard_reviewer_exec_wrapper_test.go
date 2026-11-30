package cmd

import "testing"

// The reviewer does not run PR code, through the wrapper or otherwise.
func TestReviewerGuardRefusesReviewerExec(t *testing.T) {
	for _, command := range []string{
		"gt reviewer exec -- go test ./...",
		"gt reviewer exec ls",
		"gt rev ex -- go vet ./...",
		"/usr/local/bin/gt reviewer exec -- true",
		"env X=1 gt 'reviewer' exec -- true",
		"sh -c 'gt reviewer exec -- true'",
		"echo $(gt reviewer exec -- true)",
	} {
		if _, found := runsPRCode(command); !found {
			t.Errorf("allowed %q", command)
		}
	}
}

// Wrapping a command must not hide it from the memory-write guard.
func TestMemoryWriteGuardSeesThroughReviewerExec(t *testing.T) {
	const mem = "/home/a/.claude/projects/-x/memory/evil.md"
	for _, command := range []string{
		"gt reviewer exec -- cp /tmp/a " + mem,
		"gt reviewer exec tee " + mem,
		"gt rev ex -- touch " + mem,
		"gt reviewer exec -- gt reviewer exec -- sh -c 'echo hi > " + mem + "'",
	} {
		if _, ok := bashMemoryWrite(command, "/w"); !ok {
			t.Errorf("allowed %q", command)
		}
	}
}
