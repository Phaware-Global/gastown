package beads

import (
	"testing"

	"github.com/steveyegge/gastown/internal/doltport"
)

// unforceDoltPort lets a test assert which source the Dolt port comes from,
// under gt reviewer exec's forced port too.
func unforceDoltPort(t *testing.T) {
	t.Setenv(doltport.ForceEnv, "")
}
