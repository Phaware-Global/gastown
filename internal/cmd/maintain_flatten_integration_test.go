//go:build integration && !windows

package cmd

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/steveyegge/gastown/internal/doltserver"
)

// startFlattenDolt starts a throwaway sql-server on a free loopback port over a
// temp data dir holding database "gt": a few commits, a dolt-ignored table and
// an uncommitted row.
func startFlattenDolt(t *testing.T) (*doltserver.Config, *sql.DB) {
	t.Helper()
	if _, err := exec.LookPath("dolt"); err != nil {
		t.Skip("dolt binary not installed")
	}
	t.Setenv("DOLT_ROOT_PATH", t.TempDir())
	dataDir := t.TempDir()
	dbDir := filepath.Join(dataDir, "gt")
	if err := os.Mkdir(dbDir, 0o755); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) {
		cmd := exec.Command("dolt", args...)
		cmd.Dir = dbDir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("dolt %s: %v\n%s", strings.Join(args, " "), err, out)
		}
	}
	run("config", "--global", "--add", "user.name", "flatten-test")
	run("config", "--global", "--add", "user.email", "flatten-test@example.com")
	run("init")
	run("sql", "-q", `CREATE TABLE issues (id INT PRIMARY KEY);
		CREATE TABLE wisps (id INT PRIMARY KEY);
		INSERT INTO dolt_ignore VALUES ('wisps', true);
		CALL DOLT_COMMIT('-Am', 'schema');`)
	for i := 1; i <= 3; i++ {
		run("sql", "-q", fmt.Sprintf("INSERT INTO issues VALUES (%d); CALL DOLT_COMMIT('-Am', 'issue %d');", i, i))
	}
	run("sql", "-q", "INSERT INTO issues VALUES (4); INSERT INTO wisps VALUES (1);")

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	if port == 3307 {
		t.Fatal("refusing to use the town Dolt server's port")
	}
	server := exec.Command("dolt", "sql-server", "--host", "127.0.0.1", "--port", fmt.Sprint(port))
	server.Dir = dataDir
	if err := server.Start(); err != nil {
		t.Fatalf("start dolt sql-server: %v", err)
	}
	t.Cleanup(func() {
		_ = server.Process.Kill()
		_, _ = server.Process.Wait()
	})

	db, err := sql.Open("mysql", fmt.Sprintf("root@tcp(127.0.0.1:%d)/gt?timeout=2s", port))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	for deadline := time.Now().Add(time.Minute); db.Ping() != nil; time.Sleep(200 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("dolt sql-server did not come up on port %d", port)
		}
	}
	return &doltserver.Config{Host: "127.0.0.1", Port: port, User: "root"}, db
}

// flattenSnapshot renders the history of "gt", and its branches, status and rows.
func flattenSnapshot(t *testing.T, db *sql.DB) (history, rest string) {
	t.Helper()
	read := func(query string) string {
		var s sql.NullString
		if err := db.QueryRow(query).Scan(&s); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
		return s.String
	}
	history = read("SELECT GROUP_CONCAT(commit_hash ORDER BY commit_hash) FROM `gt/main`.dolt_log")
	rest = strings.Join([]string{
		read("SELECT GROUP_CONCAT(name ORDER BY name) FROM dolt_branches"),
		read("SELECT GROUP_CONCAT(CONCAT(table_name, ':', staged, ':', status) ORDER BY table_name) FROM dolt_status"),
		read("SELECT GROUP_CONCAT(id ORDER BY id) FROM issues"),
		read("SELECT GROUP_CONCAT(id ORDER BY id) FROM wisps"),
	}, " | ")
	return history, rest
}

func flattenExec(t *testing.T, db *sql.DB, queries ...string) {
	t.Helper()
	for _, query := range queries {
		if _, err := db.Exec(query); err != nil {
			t.Errorf("%s: %v", query, err)
		}
	}
}

func TestRealDolt_MaintainFlatten(t *testing.T) {
	config, db := startFlattenDolt(t)
	_, restBefore := flattenSnapshot(t, db)

	if err := maintainFlattenDB(config, "gt", maintainFlattenOpts{}); err != nil {
		t.Fatalf("flatten: %v", err)
	}

	history, rest := flattenSnapshot(t, db)
	if commits := len(strings.Split(history, ",")); commits != 2 {
		t.Errorf("commits = %d, want 2 (root + flattened)", commits)
	}
	if rest != restBefore {
		t.Errorf("branches, status or rows changed:\n got %s\nwant %s", rest, restBefore)
	}
}

func TestRealDolt_MaintainFlattenLeavesHistory(t *testing.T) {
	const commit = "CALL DOLT_COMMIT('-Am', 'concurrent')"
	cases := []struct {
		name string
		// interfere runs mid-flatten, at the verify or the swap hook.
		interfere func(t *testing.T, db *sql.DB, branch string)
		atSwap    bool
		want      string // substring of the error
		added     int    // commits the interfering writer adds to main
	}{
		{
			name: "committed insert before swap",
			interfere: func(t *testing.T, db *sql.DB, _ string) {
				flattenExec(t, db, "INSERT INTO issues VALUES (100)", commit)
			},
			atSwap: true,
			want:   errMaintainWritersActive.Error(),
			added:  1,
		},
		{
			name: "insert into ignored table during flatten",
			interfere: func(t *testing.T, db *sql.DB, _ string) {
				flattenExec(t, db, "INSERT INTO wisps VALUES (100)")
			},
			want: errMaintainWritersActive.Error(),
		},
		{
			name: "row count mismatch",
			interfere: func(t *testing.T, db *sql.DB, branch string) {
				flattenExec(t, db, "CALL DOLT_CHECKOUT('"+branch+"')",
					"INSERT INTO issues VALUES (100)", commit, "CALL DOLT_CHECKOUT('main')")
			},
			want: "integrity: row counts differ",
		},
		{
			name: "content mismatch with equal row counts",
			interfere: func(t *testing.T, db *sql.DB, branch string) {
				flattenExec(t, db, "CALL DOLT_CHECKOUT('"+branch+"')",
					"UPDATE issues SET id = 100 WHERE id = 1", commit, "CALL DOLT_CHECKOUT('main')")
			},
			want: "integrity: content hash differs",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			config, db := startFlattenDolt(t)
			db.SetMaxOpenConns(1) // DOLT_CHECKOUT is session state
			before, _ := flattenSnapshot(t, db)

			// want is main's history as the interfering writer left it.
			want, branchName := before, ""
			interfere := func() {
				tc.interfere(t, db, branchName)
				want, _ = flattenSnapshot(t, db)
			}
			opts := maintainFlattenOpts{beforeVerify: func(branch string) {
				branchName = branch
				if !tc.atSwap {
					interfere()
				}
			}}
			if tc.atSwap {
				opts.beforeSwap = interfere
			}

			err := maintainFlattenDB(config, "gt", opts)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
			history, rest := flattenSnapshot(t, db)
			if history != want {
				t.Errorf("history changed by flatten:\n got %s\nwant %s", history, want)
			}
			if got := strings.Count(history, ",") - strings.Count(before, ","); got != tc.added {
				t.Errorf("commits added = %d, want %d", got, tc.added)
			}
			if strings.Contains(rest, "gt-flatten-") {
				t.Errorf("flatten branch left behind: %s", rest)
			}
		})
	}
}

func TestRealDolt_MaintainFlattenRefusesActiveWriter(t *testing.T) {
	config, db := startFlattenDolt(t)
	before, _ := flattenSnapshot(t, db)

	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for i := 1000; ; i++ {
			select {
			case <-stop:
				return
			case <-time.After(50 * time.Millisecond):
				flattenExec(t, db, fmt.Sprintf("INSERT INTO wisps VALUES (%d)", i))
			}
		}
	}()
	err := maintainFlattenDB(config, "gt", maintainFlattenOpts{
		quiet:        time.Second,
		beforeVerify: func(string) { t.Error("flatten branch built despite an active writer") },
	})
	close(stop)
	<-done

	if !errors.Is(err, errMaintainWritersActive) {
		t.Fatalf("error = %v, want writers active", err)
	}
	if history, _ := flattenSnapshot(t, db); history != before {
		t.Errorf("history changed:\n got %s\nwant %s", history, before)
	}
}

// gt dolt rebase compares the rebased branch with main before it swaps them:
// a branch that differs is refused, one that matches is accepted.
func TestRealDolt_RebaseVerifyBeforeSwap(t *testing.T) {
	_, db := startFlattenDolt(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	flattenExec(t, db, "CALL DOLT_BRANCH('compact-work', 'main')")
	if err := rebaseVerifyBeforeSwap(ctx, db, "compact-work"); err != nil {
		t.Fatalf("identical branch refused: %v", err)
	}

	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	for _, query := range []string{
		"USE `gt/compact-work`",
		"INSERT INTO issues VALUES (99)",
		"CALL DOLT_COMMIT('-Am', 'diverge')",
	} {
		if _, err := conn.ExecContext(ctx, query); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	err = rebaseVerifyBeforeSwap(ctx, db, "compact-work")
	if !errors.Is(err, errMaintainIntegrity) {
		t.Fatalf("diverged branch: err = %v, want an integrity error", err)
	}
}
