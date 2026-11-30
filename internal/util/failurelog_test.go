package util

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
)

func TestFailureLog(t *testing.T) {
	output := "⚠ gt binary is stale\n" +
		"✓ Polecat Toast spawned (session start deferred)\n" +
		"Warning: could not store fields\n" +
		"Error: starting polecat session: worker-attach exited status 1\n" +
		"ssh: connect: no route to host\n" +
		"Usage:\n  gt sling [flags]\n\nFlags:\n  -h, --help\n"

	summary, lines := FailureLog(errors.New("exit status 1"), output)

	wantSummary := "exit status 1: Error: starting polecat session: worker-attach exited status 1 ssh: connect: no route to host"
	if summary != wantSummary {
		t.Errorf("summary = %q, want %q", summary, wantSummary)
	}
	want := []string{
		"warning: ⚠ gt binary is stale",
		"output: ✓ Polecat Toast spawned (session start deferred)",
		"warning: could not store fields",
		"error: starting polecat session: worker-attach exited status 1",
		"error: ssh: connect: no route to host",
	}
	if !slices.Equal(lines, want) {
		t.Errorf("lines = %q, want %q", lines, want)
	}
}

func TestFailureLogSummaryFallbacks(t *testing.T) {
	for output, want := range map[string]string{
		"": "exit status 2",
		"Error: bead x is already hooked to y\nUse --force to re-sling\n": "exit status 2: Error: bead x is already hooked to y Use --force to re-sling",
		"⚠ stale\nbead not found\n":                                       "exit status 2: bead not found",
		"\x1b[33m⚠\x1b[0m stale\n":                                        "exit status 2: ⚠ stale",
		"Usage: gt sling <bead>\n\n":                                      "exit status 2: Usage: gt sling <bead>",
	} {
		if got, _ := FailureLog(errors.New("exit status 2"), output); got != want {
			t.Errorf("FailureLog(%q) summary = %q, want %q", output, got, want)
		}
	}
}

func TestFailureLogBoundsLongOutput(t *testing.T) {
	var b strings.Builder
	for i := range 500 {
		fmt.Fprintf(&b, "line %d\n", i)
	}
	_, lines := FailureLog(errors.New("exit status 1"), b.String())
	if len(lines) != failureLogHead+failureLogTail+1 {
		t.Fatalf("len(lines) = %d", len(lines))
	}
	if lines[0] != "output: line 0" || lines[len(lines)-1] != "output: line 499" {
		t.Errorf("first and last lines not kept: %q, %q", lines[0], lines[len(lines)-1])
	}
}
