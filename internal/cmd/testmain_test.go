//go:build !integration

package cmd

import (
	"os"
	"testing"

	"github.com/steveyegge/gastown/internal/testutil/gitenv"
	"github.com/steveyegge/gastown/internal/testutil/prodguard"
)

// The integration build has its own TestMain.
func TestMain(m *testing.M) {
	done := prodguard.Install()
	gitenv.ClearInheritedConfig()
	os.Exit(done(m.Run()))
}
