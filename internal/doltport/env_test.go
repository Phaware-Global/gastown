package doltport

import (
	"slices"
	"testing"
)

func TestApplyReplacesEveryClientVariable(t *testing.T) {
	base := []string{
		"PATH=/bin",
		"GT_DOLT_HOST=db.example.com",
		"BEADS_DOLT_SERVER_HOST=db.example.com",
		"BEADS_DOLT_SERVER_SOCKET=/tmp/mysql.sock",
		"BEADS_DOLT_SERVER_PORT=3307",
	}
	t.Setenv(ForceEnv, "")
	if got := Apply(base); !slices.Equal(got, base) {
		t.Errorf("unforced Apply = %v, want it unchanged", got)
	}
	if err := Refuse("stopping"); err != nil {
		t.Errorf("unforced Refuse = %v", err)
	}

	t.Setenv(ForceEnv, "4001")
	got := Apply(base)
	for _, want := range []string{
		"PATH=/bin", "GT_DOLT_PORT=4001", "BEADS_DOLT_PORT=4001", "BEADS_DOLT_SERVER_PORT=4001",
		"GT_DOLT_HOST=127.0.0.1", "BEADS_DOLT_SERVER_HOST=127.0.0.1",
		"BEADS_DOLT_SERVER_SOCKET=", "BEADS_DOLT_AUTO_START=0",
	} {
		if !slices.Contains(got, want) {
			t.Errorf("Apply missing %q in %v", want, got)
		}
	}
	if len(got) != 8 {
		t.Errorf("Apply left duplicates: %v", got)
	}
	if err := Refuse("stopping"); err == nil {
		t.Error("forced Refuse = nil")
	}
}
