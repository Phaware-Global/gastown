package daemon

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// A lifecycle restart is refused for a polecat on restart hold, and only for a
// polecat.
func TestCheckRestartHold(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell stub")
	}
	for _, tt := range []struct {
		name, identity, labels string
		wantErr                bool
	}{
		{name: "held polecat", identity: "testrig-polecat-toast", labels: `["restart-hold"]`, wantErr: true},
		{name: "free polecat", identity: "testrig-polecat-toast", labels: `[]`},
		{name: "witness", identity: "testrig-witness", labels: `["restart-hold"]`},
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
			stub := "#!/bin/sh\ncase \"$*\" in *show*) cat <<'EOF'\n[{\"id\":\"x\",\"labels\":" + tt.labels + "}]\nEOF\n;; esac\n"
			if err := os.WriteFile(filepath.Join(bin, "bd"), []byte(stub), 0o755); err != nil { //nolint:gosec // G306: test stub must be executable
				t.Fatal(err)
			}
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			d := &Daemon{config: &Config{TownRoot: town}}

			if err := d.checkRestartHold(tt.identity); (err != nil) != tt.wantErr {
				t.Errorf("checkRestartHold(%q) = %v, want error %v", tt.identity, err, tt.wantErr)
			}
		})
	}
}
