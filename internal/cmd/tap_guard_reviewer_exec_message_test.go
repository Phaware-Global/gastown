package cmd

import (
	"os"
	"strings"
	"testing"
)

// The block message is an instruction to the reviewer, which does not run PR
// code by any route.
func TestReviewerExecBlockForbidsRunningPRCode(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.WriteString(`{"tool_input":{"command":"go test ./..."}}`); err != nil {
		t.Fatal(err)
	}
	_ = w.Close()
	old := os.Stdin
	os.Stdin = r
	t.Cleanup(func() { os.Stdin = old; _ = r.Close() })

	var blocked error
	message := captureStderr(t, func() {
		blocked = tapGuardReviewerExecCmd.RunE(tapGuardReviewerExecCmd, nil)
	})
	if blocked == nil {
		t.Fatal("go test was not blocked")
	}
	if !strings.Contains(message, "Do not run PR code") {
		t.Errorf("message does not forbid running PR code:\n%s", message)
	}
	if strings.Contains(message, "reviewer exec") {
		t.Errorf("message offers the wrapper:\n%s", message)
	}
}
