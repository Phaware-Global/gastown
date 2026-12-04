package cmd

import (
	"strings"
	"testing"
	"time"

	"github.com/steveyegge/gastown/internal/git"
	"github.com/steveyegge/gastown/internal/refinery"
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

// retargetedProvider is a PR whose base is not the branch it is to merge into.
type retargetedProvider struct{ refinery.PRProvider }

func (retargetedProvider) CurrentHeadSHA(int) (string, error)               { return strings.Repeat("a", 40), nil }
func (retargetedProvider) BaseBranch(int) (string, error)                   { return "develop", nil }
func (retargetedProvider) Approvals(int) (map[string]git.PRApproval, error) { return nil, nil }
func (retargetedProvider) IsPRApprovedBy(int, string) (bool, error)         { return false, nil }

func TestPollForApproval_WrongBaseReturnsAtOnce(t *testing.T) {
	defer func(timeout, interval time.Duration) {
		refPrWaitApprovalTO, refPrWaitApprovalInt = timeout, interval
	}(refPrWaitApprovalTO, refPrWaitApprovalInt)
	refPrWaitApprovalTO, refPrWaitApprovalInt = 200*time.Millisecond, 10*time.Millisecond

	provider := retargetedProvider{}
	coverage := &refinery.ApprovalCoverage{
		Provider: provider,
		Approver: "kevin",
		Target:   func(int) (string, error) { return "main", nil },
	}
	polls := 0
	err := pollForApproval(provider, 1, "kevin", 0, func() error {
		polls++
		_, err := coverage.Check(1)
		return err
	})
	if err == nil || polls != 1 || strings.Contains(err.Error(), "timeout") {
		t.Fatalf("after %d polls err = %v; want the base mismatch from the first poll", polls, err)
	}
	for _, want := range []string{"develop", "main"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not name %s", err, want)
		}
	}
}
