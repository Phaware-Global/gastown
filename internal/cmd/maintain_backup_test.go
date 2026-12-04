package cmd

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/steveyegge/gastown/internal/doltserver"
)

// fakeDoltBackup puts a dolt on PATH that runs list for "dolt backup" and sync
// for "dolt backup sync <name>".
func fakeDoltBackup(t *testing.T, list, sync string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("needs a shell script on PATH")
	}
	bin := t.TempDir()
	script := "#!/bin/sh\nif [ \"$2\" = sync ]; then\n" + sync + "\nelse\n" + list + "\nfi\n"
	if err := os.WriteFile(filepath.Join(bin, "dolt"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestMaintainRewritesHistoryOnlyAfterBackup(t *testing.T) {
	const listed = "echo hq-backup"
	tests := []struct {
		name        string
		list, sync  string
		listTimeout time.Duration
		wantRewrite bool
		wantErr     string
	}{
		{name: "listing times out", list: "exec sleep 5", sync: "exit 0",
			listTimeout: 200 * time.Millisecond, wantErr: "hq"},
		{name: "listing errors", list: "echo locked >&2; exit 1", sync: "exit 0", wantErr: "hq"},
		{name: "sync fails", list: listed, sync: "echo disk full >&2; exit 1", wantErr: "hq"},
		{name: "no backup configured", list: "echo origin", sync: "exit 0"},
		{name: "backup succeeds", list: listed, sync: "exit 0", wantRewrite: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakeDoltBackup(t, tt.list, tt.sync)
			dataDir := t.TempDir()
			if err := os.Mkdir(filepath.Join(dataDir, "hq"), 0o755); err != nil {
				t.Fatal(err)
			}
			if tt.listTimeout == 0 {
				tt.listTimeout = 30 * time.Second
			}
			count := func(string) (int, error) { return 500, nil }

			var flattened, collected []string
			infos := maintainPlanDatabases(dataDir, []string{"hq"}, count, tt.listTimeout)
			err := maintainExecute(dataDir, infos, 100, maintainOps{
				reap:    func(string) (int, error) { return 0, nil },
				count:   count,
				flatten: func(db string) error { flattened = append(flattened, db); return nil },
				gc:      func(db string) error { collected = append(collected, db); return nil },
			})

			var want []string
			if tt.wantRewrite {
				want = []string{"hq"}
			}
			if !slices.Equal(flattened, want) {
				t.Errorf("flattened = %v, want %v", flattened, want)
			}
			if !slices.Equal(collected, want) {
				t.Errorf("gc ran on %v, want %v", collected, want)
			}
			switch {
			case tt.wantErr == "" && err != nil:
				t.Errorf("unexpected error: %v", err)
			case tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)):
				t.Errorf("error = %v, want one naming %q", err, tt.wantErr)
			}
		})
	}
}

func TestMaintainReportsUnflattenedDatabases(t *testing.T) {
	// The refusals come from the real integrity compare.
	mismatch := doltserver.CompareFlattenContents(doltserver.FlattenContents{Hash: "a"}, doltserver.FlattenContents{Hash: "b"})
	tests := []struct {
		name    string
		errs    map[string]error // flatten result per database
		want    []string         // substrings of the summary
		wantErr string
	}{
		{name: "all flattened",
			want: []string{"Maintenance complete", "Databases flattened: 2\n"}},
		{name: "integrity compare refuses",
			errs:    map[string]error{"hq": mismatch, "gt": mismatch},
			want:    []string{"Databases flattened: 0\n", "Databases flatten refused: 2 (hq, gt)"},
			wantErr: "flatten refused for 2 database(s): hq, gt"},
		{name: "writers active on one database",
			errs:    map[string]error{"gt": fmt.Errorf("%w: database changed", errMaintainWritersActive)},
			want:    []string{"Databases flattened: 1\n", "Databases flatten refused: 1 (gt)"},
			wantErr: "flatten refused for 1 database(s): gt"},
		{name: "flatten errors",
			errs:    map[string]error{"hq": errors.New("connection lost")},
			want:    []string{"Databases flattened: 1\n", "Databases flatten failed: 1 (hq)"},
			wantErr: "flatten failed for 1 database(s): hq"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakeDoltBackup(t, "echo hq-backup; echo gt-backup", "exit 0")
			dataDir := t.TempDir()
			for _, db := range []string{"hq", "gt"} {
				if err := os.Mkdir(filepath.Join(dataDir, db), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			count := func(string) (int, error) { return 500, nil }
			infos := maintainPlanDatabases(dataDir, []string{"hq", "gt"}, count, 30*time.Second)

			var err error
			out := captureStdout(t, func() {
				err = maintainExecute(dataDir, infos, 100, maintainOps{
					reap:    func(string) (int, error) { return 0, nil },
					count:   count,
					flatten: func(db string) error { return tt.errs[db] },
					gc:      func(string) error { return nil },
				})
			})

			for _, want := range tt.want {
				if !strings.Contains(out, want) {
					t.Errorf("output lacks %q:\n%s", want, out)
				}
			}
			if tt.wantErr == "" {
				if err != nil {
					t.Errorf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || err.Error() != tt.wantErr {
				t.Errorf("error = %v, want %q", err, tt.wantErr)
			}
			if strings.Contains(out, "Maintenance complete") {
				t.Errorf("output reports success:\n%s", out)
			}
		})
	}
}

func TestMaintainQuoteDBName(t *testing.T) {
	tests := []struct {
		name string
		want string // empty: the name is refused
	}{
		{name: "hq", want: "`hq`"},
		{name: "My_rig2", want: "`My_rig2`"},
		{name: ""},
		{name: "a`b"},
		{name: "a'b"},
		{name: `a"b`},
		{name: "a;b"},
		{name: "a b"},
		{name: "a-b"},
		{name: "a.b"},
		{name: "hq\n"},
	}
	for _, tt := range tests {
		got, err := maintainQuoteDBName(tt.name)
		if got != tt.want || (err == nil) != (tt.want != "") {
			t.Errorf("maintainQuoteDBName(%q) = %q, %v; want %q", tt.name, got, err, tt.want)
		}
	}
}

func TestMaintainRefusesInvalidDBName(t *testing.T) {
	const bad = "a`b"
	count := func(string) (int, error) { return 500, nil }
	infos := maintainPlanDatabases(t.TempDir(), []string{bad}, count, time.Second)
	if err := infos[0].listErr; err == nil || !strings.Contains(err.Error(), "invalid database name") {
		t.Errorf("plan error = %v, want invalid database name", err)
	}
	for step, err := range map[string]error{
		"count":   func() error { _, err := maintainCountCommits(&doltserver.Config{}, bad); return err }(),
		"flatten": maintainFlattenDB(&doltserver.Config{Port: 1}, bad, maintainFlattenOpts{}),
	} {
		if err == nil || !strings.Contains(err.Error(), "invalid database name") {
			t.Errorf("%s error = %v, want invalid database name", step, err)
		}
	}
}
