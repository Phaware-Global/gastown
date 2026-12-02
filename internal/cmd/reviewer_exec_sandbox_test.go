package cmd

import (
	"io"
	"os"
	"strings"
	"testing"
)

// Run from outside any rig the sandbox has no settings, so it must refuse with
// exit 111 and say so, not run the command some other way.
func TestReviewerExecSandboxUnavailableExits111(t *testing.T) {
	t.Chdir(t.TempDir())
	reviewerExecSandbox = true
	t.Cleanup(func() { reviewerExecSandbox = false })

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stderr := os.Stderr
	os.Stderr = w
	runErr := reviewerExecCmd.RunE(reviewerExecCmd, []string{"touch", "ran"})
	os.Stderr = stderr
	w.Close()
	msg, _ := io.ReadAll(r)

	if code, ok := IsSilentExit(runErr); !ok || code != 111 {
		t.Fatalf("got %v, want silent exit 111", runErr)
	}
	if !strings.Contains(string(msg), "gt reviewer exec: sandbox unavailable (") || !strings.Contains(string(msg), "); PR command not run") {
		t.Errorf("message: %q", msg)
	}
	if _, err := os.Stat("ran"); err == nil {
		t.Error("the command ran")
	}
}

func TestReviewerExecSandboxFlagsNeedSandbox(t *testing.T) {
	reviewerExecSelftest = true
	t.Cleanup(func() { reviewerExecSelftest = false })
	if err := reviewerExecCmd.RunE(reviewerExecCmd, nil); err == nil {
		t.Error("--selftest without --sandbox was accepted")
	}
}
