package cmd

import "testing"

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
