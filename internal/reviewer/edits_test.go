package reviewer

import (
	"strings"
	"testing"
)

func twoLensResults(t *testing.T) []PerspectiveResult {
	t.Helper()
	var out []PerspectiveResult
	for _, answer := range []string{goodAnswer, adversarialAnswer} {
		r, err := ParsePerspectiveResult([]byte(answer))
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, *r)
	}
	return out
}

const adversarialAnswer = `{"perspective":"adversarial","verdict":"same defect","findings":[` +
	`{"path":"a.go","line":4,"priority":"medium","title":"also first","body":"adv body"}]}`

// gateManifest changes line 4 of a.go and of c.go; b.go is outside the diff.
var gateManifest = ParseDiffManifest("+++ b/a.go\n@@ -4 +4 @@\n+++ b/c.go\n@@ -4 +4 @@\n")

// gateResults holds a blocking high at security:1 and, from another lens, lows
// that can each demote it: off the diff, or needing work off the diff.
func gateResults() []PerspectiveResult {
	return []PerspectiveResult{
		{Perspective: "security", Verdict: "blocking", Findings: []Finding{
			{Path: "a.go", Line: 4, Priority: "high", Title: "hole", Perspective: "security"},
		}},
		{Perspective: "adversarial", Verdict: "nits", Findings: []Finding{
			{Path: "b.go", Line: 1, Priority: "low", Title: "elsewhere", Perspective: "adversarial"},
			{Path: "a.go", Line: 4, Priority: "low", Title: "same line", Perspective: "adversarial"},
			{Path: "a.go", Line: 9, Priority: "low", Title: "wider fix", Perspective: "adversarial",
				RemediationPaths: []string{"b.go"}},
		}},
	}
}

func TestConsolidateWithEditsKeepsBlockingVerdict(t *testing.T) {
	// The third low is out of the way unless a case moves it.
	if got := Consolidate(gateResults(), testSHA, gateManifest).ReviewEvent(); got != "REQUEST_CHANGES" {
		t.Fatalf("unedited event = %s", got)
	}
	tests := []struct {
		name    string
		edits   Edits
		wantErr string
	}{
		{"merge across paths", Edits{Merge: [][]string{{"adversarial:1", "security:1"}}}, "different files"},
		{"merge pulling in an untouched file", Edits{Merge: [][]string{{"security:1", "adversarial:3"}}}, "lower security:1 from high to low"},
		{"reanchor onto such a finding", Edits{Reanchor: []ReanchorEdit{{ID: "adversarial:3", Line: 4}}}, "lower security:1 from high to low"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fs, err := ConsolidateWithEdits(gateResults(), &tc.edits, testSHA, gateManifest)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				event := ""
				if fs != nil {
					event = fs.ReviewEvent()
				}
				t.Fatalf("err = %v (event %q), want containing %q", err, event, tc.wantErr)
			}
		})
	}
}

func TestConsolidateWithEditsAllowsExplainedOrNeutralChanges(t *testing.T) {
	tests := []struct {
		name  string
		edits Edits
		event string
	}{
		{"a dropped high is explained by its reason",
			Edits{Drop: []DropEdit{{ID: "security:1", Reason: "guarded"}}}, "APPROVE"},
		{"a same-file merge that keeps the severity",
			Edits{Merge: [][]string{{"security:1", "adversarial:2"}}}, "REQUEST_CHANGES"},
		{"dropping the high a low was folded into",
			Edits{Drop: []DropEdit{{ID: "security:1", Reason: "guarded"}},
				Note: []NoteEdit{{ID: "adversarial:2", Text: "still worth a look"}}}, "APPROVE"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fs, err := ConsolidateWithEdits(gateResults(), &tc.edits, testSHA, gateManifest)
			if err != nil {
				t.Fatal(err)
			}
			if got := fs.ReviewEvent(); got != tc.event {
				t.Errorf("event = %s, want %s", got, tc.event)
			}
		})
	}
}

func TestConsolidateWithEditsRefusesDuplicatePerspectives(t *testing.T) {
	for _, second := range []string{"security", "Security"} {
		results := gateResults()
		results[1].Perspective = second
		edits := &Edits{Drop: []DropEdit{{ID: "security:1", Reason: "r"}}}
		for _, e := range []*Edits{edits, nil} {
			_, err := ConsolidateWithEdits(results, e, testSHA, nil)
			if err == nil || !strings.Contains(err.Error(), "two results") {
				t.Errorf("%s: err = %v, want a duplicate refusal", second, err)
			}
		}
	}
}

func TestConsolidateWithEditsRefusesOverriddenReanchor(t *testing.T) {
	merge := [][]string{{"adversarial:2", "adversarial:3"}}
	tests := []struct {
		name    string
		edits   Edits
		wantErr string
	}{
		{"merged onto another anchor",
			Edits{Merge: merge, Reanchor: []ReanchorEdit{{ID: "adversarial:3", Line: 12}}}, "no effect"},
		{"reanchored twice",
			Edits{Reanchor: []ReanchorEdit{{ID: "adversarial:3", Line: 12}, {ID: "adversarial:3", Line: 13}}}, "twice"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ConsolidateWithEdits(gateResults(), &tc.edits, testSHA, nil)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want containing %q", err, tc.wantErr)
			}
		})
	}
	// The first id of a merge supplies the anchor, so moving it takes effect.
	edits := &Edits{Merge: merge, Reanchor: []ReanchorEdit{{ID: "adversarial:2", Line: 12}}}
	if _, err := ConsolidateWithEdits(gateResults(), edits, testSHA, nil); err != nil {
		t.Fatal(err)
	}
}

func TestParseEditsRefusesBaseSHA(t *testing.T) {
	_, err := ParseEdits([]byte(`{"base_sha":"abc123"}`))
	if err == nil || !strings.Contains(err.Error(), "--base-sha") {
		t.Fatalf("err = %v, want a pointer to --base-sha", err)
	}
}

// Coordinator text must not be able to hide what the review body discloses.
func TestCoordinatorTextCannotOpenMarkup(t *testing.T) {
	const hide = "x <!-- <details> </p> y"
	fs, err := ConsolidateWithEdits(twoLensResults(t), &Edits{
		Drop:    []DropEdit{{ID: "security:2", Reason: hide}},
		Reword:  []RewordEdit{{ID: "security:1", Title: hide, Body: hide, Suggestion: hide}},
		Note:    []NoteEdit{{ID: "security:1", Text: hide}},
		Verdict: map[string]string{"security": hide},
		BaseSHA: "abc1234", BaseReason: hide,
	}, testSHA, nil)
	if err != nil {
		t.Fatal(err)
	}
	rendered := fs.SummaryBody(testSHA)
	for _, f := range fs.Findings {
		rendered += "\n" + f.FormatBody()
	}
	for _, opener := range []string{"<!--", "<details", "</p"} {
		if strings.Contains(rendered, opener) {
			t.Errorf("%q survived:\n%s", opener, rendered)
		}
	}
	// A comparison is not markup and stays as written.
	if got := neutralizeMarkup("a < b <= c"); got != "a < b <= c" {
		t.Errorf("neutralizeMarkup changed plain text: %q", got)
	}
}
