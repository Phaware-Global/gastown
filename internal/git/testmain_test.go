package git

import (
	"os"
	"testing"

	"github.com/steveyegge/gastown/internal/testutil/gitenv"
	"github.com/steveyegge/gastown/internal/testutil/prodguard"
)

func TestMain(m *testing.M) {
	done := prodguard.Install()
	gitenv.ClearInheritedConfig()
	os.Exit(done(m.Run()))
}

func TestHookTestsIgnoreInheritedHooksPath(t *testing.T) {
	gitenv.RequirePassUnderHooksOverride(t, "TestCommitNoVerify_BypassesHook")
}
