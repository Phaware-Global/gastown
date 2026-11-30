package doltserver

import (
	"strings"
	"testing"

	"github.com/steveyegge/gastown/internal/doltport"
)

func TestForcedDoltPortForcesLoopback(t *testing.T) {
	t.Setenv("GT_DOLT_HOST", "192.0.2.1")
	t.Setenv(doltport.ForceEnv, "4001")
	config := DefaultConfig(t.TempDir())
	if got := config.HostPort(); got != "127.0.0.1:4001" || config.IsRemote() {
		t.Errorf("HostPort = %s, remote = %v, want local 127.0.0.1:4001", got, config.IsRemote())
	}
}

// A forced port that nothing serves must not leave the town's databases to be
// initialised or removed on disk.
func TestForcedDoltPortRefusesDatabaseChanges(t *testing.T) {
	t.Setenv(doltport.ForceEnv, "1")
	town := t.TempDir()
	_, _, initErr := InitRig(town, "somerig")
	for name, err := range map[string]error{
		"InitRig":        initErr,
		"RemoveDatabase": RemoveDatabase(town, "somerig", true),
	} {
		if err == nil || !strings.Contains(err.Error(), doltport.ForceEnv) {
			t.Errorf("%s = %v, want a refusal naming %s", name, err, doltport.ForceEnv)
		}
	}
}
