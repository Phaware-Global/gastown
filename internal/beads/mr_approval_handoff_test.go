package beads

import (
	"strings"
	"testing"
)

func TestMRFields_ApprovalHandoffRoundTrip(t *testing.T) {
	want := MRFields{
		Branch:                 "polecat/x",
		ApprovalHandoffSHA:     "abc",
		ApprovalHandoffPatchID: "def.123",
		ApprovalHandoffBase:    "main",
		ApprovalHandoffBaseSHA: "bbb",
		ApprovalHandoffAt:      "2026-01-01T00:00:00Z",
		ApprovalHandoffAsked:   "true",
	}
	issue := &Issue{Description: FormatMRFields(&want) + "\n\nprose"}
	got := ParseMRFields(issue)
	if got == nil || *got != want {
		t.Fatalf("parsed %+v, want %+v", got, want)
	}
	got.ApprovalHandoffSHA = "fff"
	desc := SetMRFields(issue, got)
	if n := strings.Count(desc, "approval_handoff_"); n != 6 || !strings.Contains(desc, "approval_handoff_sha: fff") {
		t.Errorf("rewrite duplicated or kept stale handoff lines:\n%s", desc)
	}
}
