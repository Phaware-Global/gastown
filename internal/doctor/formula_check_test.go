package doctor

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/steveyegge/gastown/internal/formula"
)

func TestNewFormulaCheck(t *testing.T) {
	check := NewFormulaCheck()
	if check.Name() != "formulas" {
		t.Errorf("Name() = %q, want %q", check.Name(), "formulas")
	}
	if !check.CanFix() {
		t.Error("FormulaCheck should be fixable")
	}
}

func TestFormulaCheck_Run_AllOK(t *testing.T) {
	tmpDir := t.TempDir()

	// Provision formulas fresh
	_, err := formula.ProvisionFormulas(tmpDir)
	if err != nil {
		t.Fatalf("ProvisionFormulas() error: %v", err)
	}

	check := NewFormulaCheck()
	ctx := &CheckContext{TownRoot: tmpDir}

	result := check.Run(ctx)

	if result.Status != StatusOK {
		t.Errorf("Status = %v, want %v", result.Status, StatusOK)
	}
}

func TestFormulaCheck_Run_Missing(t *testing.T) {
	tmpDir := t.TempDir()

	// Provision formulas
	_, err := formula.ProvisionFormulas(tmpDir)
	if err != nil {
		t.Fatalf("ProvisionFormulas() error: %v", err)
	}

	// Delete a formula
	formulasDir := filepath.Join(tmpDir, ".beads", "formulas")
	formulaPath := filepath.Join(formulasDir, "mol-deacon-patrol.formula.toml")
	if err := os.Remove(formulaPath); err != nil {
		t.Fatal(err)
	}

	check := NewFormulaCheck()
	ctx := &CheckContext{TownRoot: tmpDir}

	result := check.Run(ctx)

	if result.Status != StatusWarning {
		t.Errorf("Status = %v, want %v", result.Status, StatusWarning)
	}
	if result.FixHint == "" {
		t.Error("should have FixHint")
	}
}

func TestFormulaCheck_Fix(t *testing.T) {
	tmpDir := t.TempDir()

	// Provision formulas
	_, err := formula.ProvisionFormulas(tmpDir)
	if err != nil {
		t.Fatalf("ProvisionFormulas() error: %v", err)
	}

	// Delete a formula
	formulasDir := filepath.Join(tmpDir, ".beads", "formulas")
	formulaPath := filepath.Join(formulasDir, "mol-deacon-patrol.formula.toml")
	if err := os.Remove(formulaPath); err != nil {
		t.Fatal(err)
	}

	check := NewFormulaCheck()
	ctx := &CheckContext{TownRoot: tmpDir}

	// Run fix
	if err := check.Fix(ctx); err != nil {
		t.Fatalf("Fix() error: %v", err)
	}

	// Verify formula was restored
	if _, err := os.Stat(formulaPath); os.IsNotExist(err) {
		t.Error("formula should have been restored")
	}

	// Re-run check - should be OK now
	result := check.Run(ctx)
	if result.Status != StatusOK {
		t.Errorf("after fix, Status = %v, want %v", result.Status, StatusOK)
	}
}

// A locally modified copy shadows the built-in formula and is never updated, so
// it must be reported once the built-in formula has moved on without it.
func TestFormulaCheck_Run_ModifiedCopies(t *testing.T) {
	const name = "mol-refinery-patrol.formula.toml"
	tests := []struct {
		name string
		// builtinChanged records an older built-in formula as the installed one.
		builtinChanged bool
		wantStatus     CheckStatus
		wantDetail     string
	}{
		{"built on the current formula", false, StatusOK, "locally modified (skipping)"},
		{"built on an older formula", true, StatusWarning, "stale"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			townRoot := t.TempDir()
			if _, err := formula.ProvisionFormulas(townRoot); err != nil {
				t.Fatal(err)
			}
			formulas := filepath.Join(townRoot, ".beads", "formulas")
			custom := []byte("# local copy\n")
			if err := os.WriteFile(filepath.Join(formulas, name), custom, 0o644); err != nil {
				t.Fatal(err)
			}
			if tt.builtinChanged {
				recordPath := filepath.Join(formulas, ".installed.json")
				data, err := os.ReadFile(recordPath)
				if err != nil {
					t.Fatal(err)
				}
				var record formula.InstalledRecord
				if err := json.Unmarshal(data, &record); err != nil {
					t.Fatal(err)
				}
				record.Formulas[name] = "hash-of-an-older-built-in"
				if data, err = json.Marshal(record); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(recordPath, data, 0o644); err != nil {
					t.Fatal(err)
				}
			}

			check := NewFormulaCheck()
			ctx := &CheckContext{TownRoot: townRoot}
			// Check-only: fixing must leave the local copy and the report alone.
			if err := check.Fix(ctx); err != nil {
				t.Fatal(err)
			}
			result := check.Run(ctx)

			if result.Status != tt.wantStatus {
				t.Errorf("status = %v, want %v (%s)", result.Status, tt.wantStatus, result.Message)
			}
			details := strings.Join(result.Details, "\n")
			if !strings.Contains(details, name) || !strings.Contains(details, tt.wantDetail) {
				t.Errorf("details = %q, want %s reported with %q", details, name, tt.wantDetail)
			}
			if tt.builtinChanged && !strings.Contains(result.FixHint, "gt doctor --fix") {
				t.Errorf("fix hint = %q, want how to refresh the copy", result.FixHint)
			}
			after, err := os.ReadFile(filepath.Join(formulas, name))
			if err != nil || string(after) != string(custom) {
				t.Errorf("local copy changed: %q, %v", after, err)
			}
		})
	}
}
