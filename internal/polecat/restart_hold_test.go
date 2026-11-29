package polecat

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestRestartHeld(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell stub")
	}
	for _, tt := range []struct {
		name, show    string
		want, wantErr bool
	}{
		{name: "held", show: `echo '[{"id":"x","labels":["gt:agent","restart-hold"]}]'`, want: true},
		{name: "not held", show: `echo '[{"id":"x","labels":["gt:agent"]}]'`},
		{name: "no agent bead", show: `echo 'Error: no issue found matching "x"' >&2; exit 1`},
		{name: "unreadable", show: `echo 'dial tcp: connection refused' >&2; exit 1`, wantErr: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			town, bin := t.TempDir(), t.TempDir()
			for _, dir := range []string{"mayor", ".beads", "testrig"} {
				if err := os.MkdirAll(filepath.Join(town, dir), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(filepath.Join(town, "mayor", "town.json"), []byte(`{"name":"test"}`), 0o644); err != nil {
				t.Fatal(err)
			}
			stub := "#!/bin/sh\ncase \"$*\" in *show*) " + tt.show + " ;; esac\n"
			if err := os.WriteFile(filepath.Join(bin, "bd"), []byte(stub), 0o755); err != nil { //nolint:gosec // G306: test stub must be executable
				t.Fatal(err)
			}
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

			got, err := RestartHeld(town, "testrig", "toast")

			if got != tt.want || (err != nil) != tt.wantErr {
				t.Errorf("RestartHeld = %v, %v; want %v, error %v", got, err, tt.want, tt.wantErr)
			}
		})
	}
}
