package beads

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/steveyegge/gastown/internal/doltport"
)

// Every environment built for bd reaches the forced port on loopback, whatever
// the process inherited or the beads directory records.
func TestForcedDoltPortCoversEveryBDEnv(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "metadata.json"),
		[]byte(`{"dolt_server_host":"db.example.com","dolt_server_port":3307}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(doltport.ForceEnv, "4001")
	t.Setenv("GT_DOLT_PORT", "3307")
	t.Setenv("BEADS_DOLT_PORT", "3307")
	t.Setenv("BEADS_DOLT_SERVER_HOST", "db.example.com")
	base := os.Environ()

	for label, env := range map[string][]string{
		"pinned":                  BuildPinnedBDEnv(base, dir),
		"pinned, no dir":          BuildPinnedBDEnv(base, ""),
		"routing":                 BuildRoutingBDEnv(base, dir),
		"override":                overrideDoltEnvFromBeadsDir(base, dir),
		"isolated run":            NewIsolated(dir).buildRunEnv(),
		"isolated routing":        NewIsolated(dir).buildRoutingEnv(),
		"isolated with port":      NewIsolatedWithPort(dir, 3307).buildRunEnv(),
		"isolated routing + port": NewIsolatedWithPort(dir, 3307).buildRoutingEnv(),
	} {
		for key, want := range map[string]string{
			"BEADS_DOLT_PORT":        "4001",
			"BEADS_DOLT_SERVER_HOST": "127.0.0.1",
		} {
			if got := envValue(env, key); got != want {
				t.Errorf("%s: %s = %q, want %s", label, key, got, want)
			}
		}
		if got := envValue(env, "GT_DOLT_PORT"); got != "" && got != "4001" {
			t.Errorf("%s: GT_DOLT_PORT = %q, want 4001 or unset", label, got)
		}
	}
}
