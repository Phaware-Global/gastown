package cmd

import (
	"testing"

	"github.com/steveyegge/gastown/internal/rig"
)

func TestApprovalCoverageForCLI_IsFullyWired(t *testing.T) {
	r := &rig.Rig{Name: "r", Path: t.TempDir()}
	coverage, err := approvalCoverageForCLI(r, "", "kevin", 1)
	if err != nil {
		t.Fatal(err)
	}
	if coverage.Provider == nil || coverage.Git == nil || coverage.Store == nil || coverage.Target == nil {
		t.Fatalf("coverage gate is missing a dependency: %+v", coverage)
	}
}
