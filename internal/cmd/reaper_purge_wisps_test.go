package cmd

import (
	"strings"
	"testing"

	"github.com/steveyegge/gastown/internal/reaper"
)

func TestReaperPurgeWispsDefaultsToDryRun(t *testing.T) {
	flags := reaperPurgeWispsCmd.Flags()
	if apply := flags.Lookup("apply"); apply == nil || apply.DefValue != "false" {
		t.Errorf("--apply = %+v, want a flag that defaults to false", apply)
	}
	if flags.Lookup("dry-run") != nil {
		t.Error("--dry-run should not exist beside --apply")
	}

	defer func(db string) { reaperDB = db }(reaperDB)
	reaperDB = ","
	if err := reaperPurgeWispsCmd.RunE(reaperPurgeWispsCmd, nil); err == nil || !strings.Contains(err.Error(), "no database") {
		t.Errorf("--db ',': err = %v, want a refusal, not a purge of every database", err)
	}
}

func TestPrintWispPurge(t *testing.T) {
	results := []*reaper.WispPurgeResult{{
		Database: "town",
		Purged:   map[string]int{"patrol": 3, "error": 1},
		Kept:     map[string]int{reaper.KeptReferenced: 2},
		Missing:  []string{"dependencies"},
	}}
	for _, tt := range []struct {
		applied bool
		want    []string
	}{
		{false, []string{"town: would purge 4 wisps (kept: 2 referenced by an open bead)", "error            1\n  patrol", "no table dependencies", "Use --apply"}},
		{true, []string{"town: purged 4 wisps", "Total: purged 4 wisps in 1 databases"}},
	} {
		var b strings.Builder
		printWispPurge(&b, results, tt.applied)
		for _, want := range tt.want {
			if !strings.Contains(b.String(), want) {
				t.Errorf("applied %v: output lacks %q:\n%s", tt.applied, want, b.String())
			}
		}
	}
}
