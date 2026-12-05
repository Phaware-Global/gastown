package cmd

import (
	"strings"
	"testing"

	"github.com/steveyegge/gastown/internal/formula"
	"github.com/steveyegge/gastown/internal/templates"
)

// The refinery's memory check must measure the agent (the tmux pane process).
// A shell's own PID names the throwaway shell that runs a single command.
func TestRefineryRSSCheckMeasuresPaneProcess(t *testing.T) {
	data, err := formula.GetEmbeddedFormulaContent("mol-refinery-patrol")
	if err != nil {
		t.Fatalf("reading formula: %v", err)
	}
	parsed, err := formula.Parse(data)
	if err != nil {
		t.Fatalf("parsing formula: %v", err)
	}
	var steps strings.Builder
	for _, step := range parsed.Steps {
		steps.WriteString(step.Description + "\n")
	}

	tmpl, err := templates.New()
	if err != nil {
		t.Fatalf("loading templates: %v", err)
	}
	role, err := tmpl.RenderRole("refinery", templates.RoleData{Role: "refinery", RigName: "rig"})
	if err != nil {
		t.Fatalf("rendering role: %v", err)
	}

	for source, text := range map[string]string{"formula": steps.String(), "role template": role} {
		if !strings.Contains(text, "tmux display-message -p '#{pane_pid}'") {
			t.Errorf("%s does not look up the pane PID", source)
		}
		for _, shellPID := range []string{"echo $$", "-p $$"} {
			if strings.Contains(text, shellPID) {
				t.Errorf("%s measures the shell's own PID: found %q", source, shellPID)
			}
		}
	}
}
