package polecat

import (
	"errors"
	"testing"

	"github.com/steveyegge/gastown/internal/beads"
	"github.com/steveyegge/gastown/internal/githooks"
)

type fakeAssigned struct {
	byStatus map[string][]*beads.Issue
	err      error
}

func (f fakeAssigned) List(o beads.ListOptions) ([]*beads.Issue, error) {
	return f.byStatus[o.Status], f.err
}

func TestReviewFixHooksEnv(t *testing.T) {
	work := func(desc string) map[string][]*beads.Issue {
		return map[string][]*beads.Issue{beads.StatusHooked: {{Description: desc}}}
	}
	tests := []struct {
		name       string
		assigned   fakeAssigned
		dispatched bool
		trusted    bool
	}{
		{name: "no work", assigned: fakeAssigned{}},
		{name: "ordinary work", assigned: fakeAssigned{byStatus: work("dispatched_by: mayor")}},
		{name: "review PR", assigned: fakeAssigned{byStatus: work("review_pr: 7")}, trusted: true},
		{name: "review branch", assigned: fakeAssigned{byStatus: work("review_branch: polecat/a/x")}, trusted: true},
		{name: "resumed branch", assigned: fakeAssigned{byStatus: work(`attached_vars: ["issue=x","resume_branch=polecat/a/x"]`)}, trusted: true},
		{name: "other vars", assigned: fakeAssigned{byStatus: work(`attached_vars: ["base_branch=main"]`)}},
		{name: "in progress", assigned: fakeAssigned{byStatus: map[string][]*beads.Issue{
			"in_progress": {{Description: "review_pr: 7"}}}}, trusted: true},
		{name: "dispatch known, fields not stored", assigned: fakeAssigned{}, dispatched: true, trusted: true},
		{name: "lookup fails", assigned: fakeAssigned{err: errors.New("down")}, trusted: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("GIT_CONFIG_COUNT", "0")
			town := t.TempDir()
			env := ReviewFixHooksEnv(tt.assigned, town, "rig/polecats/a", "/work/a", tt.dispatched)
			if !tt.trusted {
				if len(env) != 0 {
					t.Fatalf("env = %v, want the polecat to keep its hooks", env)
				}
				return
			}
			if env["GT_POLECAT_PATH"] != "/work/a" {
				t.Errorf("env = %v, want the worktree the pre-push guard applies to", env)
			}
			if env["GIT_CONFIG_KEY_0"] != "core.hooksPath" || env["GIT_CONFIG_VALUE_0"] != githooks.Dir(town) {
				t.Errorf("env = %v, want hooks from %s", env, githooks.Dir(town))
			}
		})
	}
}
