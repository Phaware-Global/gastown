package polecat

import (
	"os"
	"testing"

	"github.com/steveyegge/gastown/internal/testutil"
	"github.com/steveyegge/gastown/internal/testutil/gitenv"
	"github.com/steveyegge/gastown/internal/testutil/prodguard"
)

func TestMain(m *testing.M) {
	done := prodguard.Install()
	gitenv.ClearInheritedConfig()
	code := m.Run()
	testutil.TerminateDoltContainer()
	os.Exit(done(code))
}

func TestHookTestsIgnoreInheritedHooksPath(t *testing.T) {
	gitenv.RequirePassUnderHooksOverride(t, "TestRemoveWithOptions_MissingWorktreeWorkerPushDuringReleaseIsRefused")
}
