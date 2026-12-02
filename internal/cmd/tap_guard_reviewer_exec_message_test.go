package cmd

import (
	"os"
	"strings"
	"testing"
)

// The block message is an instruction to the reviewer: it names the one route
// for running PR code.
func TestReviewerExecBlockPointsAtTheWrapper(t *testing.T) {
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
	for _, want := range []string{"Do not run PR code", "gt reviewer exec -- ", "stay forbidden"} {
		if !strings.Contains(message, want) {
			t.Errorf("message lacks %q:\n%s", want, message)
		}
	}
}
