package doctor

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/steveyegge/gastown/internal/doltport"
)

func TestForcedDoltPortInServerReachableCheck(t *testing.T) {
	dir := t.TempDir()
	metadata := `{"dolt_mode":"server","dolt_server_host":"192.0.2.1","dolt_server_port":3307}`
	if err := os.WriteFile(filepath.Join(dir, "metadata.json"), []byte(metadata), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(doltport.ForceEnv, "4001")
	addr, ok := NewDoltServerReachableCheck().getServerAddr(dir, t.TempDir())
	if !ok || addr != "127.0.0.1:4001" {
		t.Errorf("getServerAddr = %q, %v, want 127.0.0.1:4001", addr, ok)
	}
}
