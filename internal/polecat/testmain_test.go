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
	// No test in this package may start the real indexer; see ensureCodegraphIndex.
	ensureCodegraphIndex = func(_, _, _ string) error { return nil }
	code := m.Run()
	testutil.TerminateDoltContainer()
	os.Exit(done(code))
}

func TestHookTestsIgnoreInheritedHooksPath(t *testing.T) {
	gitenv.RequirePassUnderHooksOverride(t, "TestRemoveWithOptions_MissingWorktreeWorkerPushDuringReleaseIsRefused")
}
