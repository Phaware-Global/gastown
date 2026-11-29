package reaper

import (
	"os"
	"testing"

	"github.com/steveyegge/gastown/internal/testutil/prodguard"
)

// The purge tests connect to their own Dolt containers; the guard keeps
// everything else off the shared server.
func TestMain(m *testing.M) {
	done := prodguard.Install()
	os.Exit(done(m.Run()))
}
