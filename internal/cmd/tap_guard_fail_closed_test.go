package cmd

import (
	"strings"
	"testing"
)

// The memory-write guard reads the word after "-c" even when an option it does
// not know, with or without a value, comes before it.
func TestMemoryWriteGuardReadsAfterCBehindUnknownOptions(t *testing.T) {
	const write = "'cp -r /tmp/memory /home/u/.claude/projects/p/'"
	for _, command := range []string{
		"zsh --emulate sh -c " + write,
		"ksh -R db -c " + write,
		"bash --unheard-of value -c " + write,
		"sh -Z value -ec " + write,
	} {
		if _, ok := bashMemoryWrite(command, "/w"); !ok {
			t.Errorf("allowed %q", command)
		}
	}
}

// Text a guard stops reading, or cannot read for certain, is not allowed
// through.
func TestGuardsFailClosedOnWhatTheyCannotRead(t *testing.T) {
	evals := strings.Repeat("eval ", maxShellDepth+1)
	for _, command := range []string{
		evals + "go test ./...",
		evals + "echo hi",
		strings.Repeat("echo $(", maxShellDepth+1) + "make" + strings.Repeat(")", maxShellDepth+1),
		"echo 'unterminated",
		`echo "unterminated`,
		"echo $(go version",
		"bash -c \"echo 'unterminated\"",
		"eval \"echo 'unterminated\"",
		"cat <<NEVER\ntext",
	} {
		if _, found := runsPRCode(command); !found {
			t.Errorf("reviewer guard allowed %q", command)
		}
	}
	for _, command := range []string{
		strings.Repeat("eval ", maxShellDepth) + "echo hi",
		"eval eval 'echo hi'",
		`echo "$(git log -1 --format="%s")"`,
		"cat > findings.json <<'EOF'\n{\"a\": \"it's\"}\nEOF",
		"git log --grep='x' | head -5",
	} {
		if what, found := runsPRCode(command); found {
			t.Errorf("reviewer guard blocked %q (as %q)", command, what)
		}
	}

	const mem = "/home/u/.claude/projects/p/memory/x.md"
	for _, command := range []string{
		evals + "cp /tmp/a " + mem,
		"cp /tmp/a " + mem + " 'unterminated",
		evals + "cp -r /tmp/memory /home/u/.claude/projects/p/",
	} {
		if _, ok := bashMemoryWrite(command, "/w"); !ok {
			t.Errorf("memory guard allowed %q", command)
		}
	}
}
