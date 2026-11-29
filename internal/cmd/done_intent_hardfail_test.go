package cmd

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// An aborted gt done clears its done-intent from the agent bead, which lives in
// the town database whatever rig the polecat works in.
func TestClearDoneIntentOnHardFailUsesTownBeads(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell stub")
	}
	town, bin := t.TempDir(), t.TempDir()
	cwd := filepath.Join(town, "testrig", "polecats", "toast")
	for _, dir := range []string{filepath.Join(town, "mayor"), filepath.Join(town, ".beads"), filepath.Join(town, "testrig", ".beads"), cwd} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(town, "mayor", "town.json"), []byte(`{"name":"test"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	calls := filepath.Join(bin, "calls")
	// The agent bead is found only through the town's beads directory.
	stub := `#!/bin/sh
case "$BEADS_DIR" in
  */testrig/*|"") echo 'Error: no issue found' >&2; exit 1 ;;
esac
case "$*" in
  *show*) echo '[{"id":"gt-agent","labels":["done-intent:COMPLETED:1"]}]' ;;
  *update*) echo "$*" >> "` + calls + `" ;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "bd"), []byte(stub), 0o755); err != nil { //nolint:gosec // G306: test stub must be executable
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("GT_SESSION", "")
	t.Setenv("BEADS_DIR", "")

	clearDoneIntentOnHardFail(cwd, town, "gt-agent", "")

	got, err := os.ReadFile(calls)
	if err != nil || !strings.Contains(string(got), "--remove-label=done-intent:COMPLETED:1") {
		t.Errorf("done-intent not removed: %q, %v", got, err)
	}
}
