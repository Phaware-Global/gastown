package polecat

import (
	"os"
	"testing"

	"github.com/steveyegge/gastown/internal/testutil"
	"github.com/steveyegge/gastown/internal/testutil/gitenv"
)

func TestMain(m *testing.M) {
	gitenv.ClearInheritedConfig()
	// No test in this package may start the real indexer; see ensureCodegraphIndex.
	ensureCodegraphIndex = func(_, _, _ string) error { return nil }
	code := m.Run()
	testutil.TerminateDoltContainer()
	os.Exit(code)
}

func TestHookTestsIgnoreInheritedHooksPath(t *testing.T) {
	gitenv.RequirePassUnderHooksOverride(t, "TestRemoveWithOptions_MissingWorktreeWorkerPushDuringReleaseIsRefused")
}
