package witness

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// A remote polecat's unsaved work is on the worker, so the witness's stop must
// not release the worker session.
func TestStopPolecatSession_KeepsTheWorkerSession(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell script as gt")
	}
	bin := t.TempDir()
	argsFile := filepath.Join(bin, "args")
	script := "#!/bin/sh\necho \"$@\" > '" + argsFile + "'\n"
	if err := os.WriteFile(filepath.Join(bin, "gt"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	if err := stopPolecatSession(bin, "myr", "slotcat"); err != nil {
		t.Fatalf("stopPolecatSession: %v", err)
	}
	got, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatal(err)
	}
	if want := "session stop myr/slotcat --force --keep-worker"; strings.TrimSpace(string(got)) != want {
		t.Errorf("gt args = %q, want %q", got, want)
	}
}
