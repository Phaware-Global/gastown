package reaper

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/steveyegge/gastown/internal/testutil"
)

var purgeWispsSchema = []string{
	`CREATE TABLE wisps (id varchar(255) PRIMARY KEY, status varchar(32) NOT NULL, issue_type varchar(32) NOT NULL DEFAULT 'task',
		wisp_type varchar(32), closed_at datetime, pinned tinyint(1) DEFAULT 0, hook_bead varchar(255) DEFAULT '')`,
	`CREATE TABLE issues (id varchar(255) PRIMARY KEY, status varchar(32) NOT NULL, hook_bead varchar(255) DEFAULT '')`,
	`CREATE TABLE wisp_labels (issue_id varchar(255), label varchar(255), PRIMARY KEY (issue_id, label))`,
	`CREATE TABLE labels (issue_id varchar(255), label varchar(255), PRIMARY KEY (issue_id, label))`,
	`CREATE TABLE wisp_events (id int AUTO_INCREMENT PRIMARY KEY, issue_id varchar(255), KEY (issue_id))`,
	`CREATE TABLE wisp_comments (id int AUTO_INCREMENT PRIMARY KEY, issue_id varchar(255), KEY (issue_id))`,
	`CREATE TABLE wisp_child_counters (parent_id varchar(255) PRIMARY KEY)`,
	`CREATE TABLE wisp_dependencies (id int AUTO_INCREMENT PRIMARY KEY, issue_id varchar(255), type varchar(32),
		depends_on_issue_id varchar(255), depends_on_wisp_id varchar(255), depends_on_external varchar(255))`,
	`CREATE TABLE dependencies (id int AUTO_INCREMENT PRIMARY KEY, issue_id varchar(255), type varchar(32),
		depends_on_issue_id varchar(255), depends_on_wisp_id varchar(255), depends_on_external varchar(255))`,
}

func purgeExec(t *testing.T, db *sql.DB, query string) {
	t.Helper()
	if _, err := db.Exec(query); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

// purgeTestDB creates a database with the wisp schema on the test server.
func purgeTestDB(t *testing.T, port, name string) *sql.DB {
	t.Helper()
	root, err := sql.Open("mysql", "root@tcp(127.0.0.1:"+port+")/")
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	purgeExec(t, root, "CREATE DATABASE "+name)
	db, err := sql.Open("mysql", "root@tcp(127.0.0.1:"+port+")/"+strings.Trim(name, "`")+"?parseTime=true")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	for _, ddl := range purgeWispsSchema {
		purgeExec(t, db, ddl)
	}
	return db
}

func purgeIDs(t *testing.T, db *sql.DB, query string) map[string]bool {
	t.Helper()
	rows, err := db.Query(query)
	if err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	defer rows.Close()
	ids := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids[id] = true
	}
	return ids
}

func TestPurgeClosedWisps(t *testing.T) {
	port := testutil.StartIsolatedDoltContainer(t)
	db := purgeTestDB(t, port, "town")
	other := purgeTestDB(t, port, "other")

	const old, young = "NOW() - INTERVAL 30 DAY", "NOW() - INTERVAL 1 DAY"
	wisp := func(id, status, issueType, wispType, closedAt string) {
		purgeExec(t, db, fmt.Sprintf("INSERT INTO wisps (id, status, issue_type, wisp_type, closed_at) VALUES ('%s', '%s', '%s', '%s', %s)",
			id, status, issueType, wispType, closedAt))
	}
	purgeExec(t, db, "INSERT INTO issues (id, status) VALUES ('open-issue', 'open'), ('closed-issue', 'closed')")
	wisp("open-wisp", "open", "task", "", "NULL")

	dep := func(table, source, depType, column, target string) string {
		return fmt.Sprintf("INSERT INTO %s (issue_id, type, %s) VALUES ('%s', '%s', '%s')", table, column, source, depType, target)
	}
	tests := []struct {
		name   string
		id     string
		status string
		typ    string
		closed string
		setup  []string // run after the wisp is inserted; %s is its id
		purged bool
	}{
		{name: "old closed", id: "plain", purged: true, setup: []string{
			"INSERT INTO wisp_labels VALUES ('%s', 'x')",
			"INSERT INTO wisp_events (issue_id) VALUES ('%s')",
			"INSERT INTO wisp_comments (issue_id) VALUES ('%s')",
			"INSERT INTO wisp_child_counters VALUES ('%s')",
			dep("wisp_dependencies", "%s", "blocks", "depends_on_issue_id", "closed-issue"),
		}},
		{name: "referenced only by a closed bead", id: "closed-ref", purged: true, setup: []string{
			dep("dependencies", "closed-issue", "blocks", "depends_on_wisp_id", "%s"),
		}},
		{name: "young closed", id: "young", closed: young},
		{name: "closed without a close time", id: "no-time", closed: "NULL"},
		{name: "open", id: "st-open", status: "open"},
		{name: "hooked", id: "st-hooked", status: "hooked"},
		{name: "in progress", id: "st-progress", status: "in_progress"},
		{name: "blocked", id: "st-blocked", status: "blocked"},
		{name: "merge request label", id: "mr-wl", setup: []string{"INSERT INTO wisp_labels VALUES ('%s', 'gt:merge-request')"}},
		{name: "merge request label in labels", id: "mr-l", setup: []string{"INSERT INTO labels VALUES ('%s', 'gt:merge-request')"}},
		{name: "merge request type", id: "mr-type", typ: "merge-request"},
		{name: "agent type", id: "agent-type", typ: "agent"},
		{name: "agent label", id: "agent-label", setup: []string{"INSERT INTO labels VALUES ('%s', 'gt:agent')"}},
		{name: "pinned", id: "pinned", setup: []string{"UPDATE wisps SET pinned = 1 WHERE id = '%s'"}},
		{name: "an open issue depends on it", id: "ref-issue", setup: []string{
			dep("dependencies", "open-issue", "blocks", "depends_on_wisp_id", "%s")}},
		{name: "an open wisp depends on it", id: "ref-wisp", setup: []string{
			dep("wisp_dependencies", "open-wisp", "blocks", "depends_on_wisp_id", "%s")}},
		{name: "step of an open molecule", id: "step-wisp", setup: []string{
			dep("wisp_dependencies", "%s", "parent-child", "depends_on_wisp_id", "open-wisp")}},
		{name: "child of an open issue", id: "step-issue", setup: []string{
			dep("wisp_dependencies", "%s", "parent-child", "depends_on_issue_id", "open-issue")}},
		{name: "child of an external parent", id: "step-ext", setup: []string{
			dep("wisp_dependencies", "%s", "parent-child", "depends_on_external", "external:other:x")}},
		{name: "hook of an open bead", id: "on-hook", setup: []string{
			"UPDATE issues SET hook_bead = '%s' WHERE id = 'open-issue'"}},
		{name: "an open bead in another database", id: "ref-ext"},
	}
	want := map[string]bool{}
	for _, tt := range tests {
		status, typ, closed := tt.status, tt.typ, tt.closed
		if status == "" {
			status = "closed"
		}
		if typ == "" {
			typ = "task"
		}
		if closed == "" {
			closed = old
		}
		wisp(tt.id, status, typ, "patrol", closed)
		for _, q := range tt.setup {
			purgeExec(t, db, strings.ReplaceAll(q, "%s", tt.id))
		}
		want[tt.id] = tt.purged
	}
	purgeExec(t, other, "INSERT INTO issues (id, status) VALUES ('elsewhere', 'open')")
	purgeExec(t, other, dep("dependencies", "elsewhere", "tracks", "depends_on_external", "external:town:ref-ext"))
	purgeExec(t, db, "CALL DOLT_COMMIT('-Am', 'seed')")

	ctx := context.Background()
	named := map[string]bool{}
	for _, d := range []*sql.DB{db, other} {
		if err := NamedByOpenBeads(ctx, d, named); err != nil {
			t.Fatal(err)
		}
	}
	opts := WispPurgeOptions{Age: 7 * 24 * time.Hour, BatchSize: 3, Named: named}
	wantTypes := map[string]int{"patrol": 2}
	before := purgeIDs(t, db, "SELECT id FROM wisps")

	dry, err := PurgeClosedWisps(ctx, db, "town", opts)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(dry.Purged, wantTypes) || !dry.DryRun {
		t.Errorf("dry run = %+v, want %v", dry, wantTypes)
	}
	if after := purgeIDs(t, db, "SELECT id FROM wisps"); len(after) != len(before) {
		t.Fatalf("dry run deleted wisps: %d of %d remain", len(after), len(before))
	}

	opts.Apply = true
	res, err := PurgeClosedWisps(ctx, db, "town", opts)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(res.Purged, wantTypes) || res.Total() != 2 {
		t.Errorf("apply = %+v, want %v", res, wantTypes)
	}
	left := purgeIDs(t, db, "SELECT id FROM wisps")
	for _, tt := range tests {
		if gone := !left[tt.id]; gone != want[tt.id] {
			t.Errorf("%s: purged = %v, want %v", tt.name, gone, want[tt.id])
		}
	}
	if !left["open-wisp"] {
		t.Error("purged the open wisp")
	}
	for _, q := range []string{
		"SELECT issue_id FROM wisp_labels", "SELECT issue_id FROM wisp_events", "SELECT issue_id FROM wisp_comments",
		"SELECT parent_id FROM wisp_child_counters", "SELECT issue_id FROM wisp_dependencies",
		"SELECT COALESCE(depends_on_wisp_id, '') FROM dependencies",
	} {
		got := purgeIDs(t, db, q)
		if got["plain"] || got["closed-ref"] {
			t.Errorf("%s: rows of a purged wisp remain: %v", q, got)
		}
	}
	if dirty := purgeIDs(t, db, "SELECT table_name FROM dolt_status WHERE table_name = 'dependencies'"); len(dirty) != 0 {
		t.Error("the dependencies change was not committed")
	}
}

// An unhealthy server stops the purge before the next batch.
func TestPurgeClosedWispsHealth(t *testing.T) {
	port := testutil.StartIsolatedDoltContainer(t)
	db := purgeTestDB(t, port, "town")
	for i := 0; i < 5; i++ {
		purgeExec(t, db, fmt.Sprintf("INSERT INTO wisps (id, status, closed_at) VALUES ('w%d', 'closed', NOW() - INTERVAL 30 DAY)", i))
	}
	slow := errors.New("server too slow")
	for _, tt := range []struct {
		name    string
		healthy int // checks that pass before the server turns slow
		purged  int
	}{
		{"slow from the start", 0, 0},
		{"slow after one batch", 2, 2},
	} {
		checks := 0
		res, err := PurgeClosedWisps(context.Background(), db, "town", WispPurgeOptions{
			Age: time.Hour, BatchSize: 2, Apply: true, Named: map[string]bool{},
			Health: func(context.Context, *sql.DB) error {
				if checks++; checks > tt.healthy {
					return slow
				}
				return nil
			},
		})
		if !errors.Is(err, slow) || res.Total() != tt.purged {
			t.Errorf("%s: purged %d, err %v; want %d and the health error", tt.name, res.Total(), err, tt.purged)
		}
	}
	if got := len(purgeIDs(t, db, "SELECT id FROM wisps")); got != 3 {
		t.Errorf("%d wisps remain, want 3", got)
	}
}

func TestLatencyCheck(t *testing.T) {
	port := testutil.StartIsolatedDoltContainer(t)
	db := purgeTestDB(t, port, "town")
	for _, tt := range []struct {
		max     time.Duration
		refused bool
	}{{time.Minute, false}, {time.Nanosecond, true}} {
		err := LatencyCheck(tt.max)(context.Background(), db)
		if (err != nil) != tt.refused {
			t.Errorf("max %v: err = %v, want refused = %v", tt.max, err, tt.refused)
		}
	}
}

func TestPurgeWispsOnServer(t *testing.T) {
	port := testutil.StartIsolatedDoltContainer(t)
	db := purgeTestDB(t, port, "town")
	other := purgeTestDB(t, port, "other")
	for _, id := range []string{"plain", "tracked"} {
		purgeExec(t, db, fmt.Sprintf("INSERT INTO wisps (id, status, closed_at) VALUES ('%s', 'closed', NOW() - INTERVAL 30 DAY)", id))
	}
	purgeExec(t, other, "INSERT INTO issues (id, status) VALUES ('elsewhere', 'open')")
	purgeExec(t, other, "INSERT INTO dependencies (issue_id, type, depends_on_external) VALUES ('elsewhere', 'tracks', 'external:town:tracked')")
	p, err := strconv.Atoi(port)
	if err != nil {
		t.Fatal(err)
	}
	run := func(opts WispPurgeOptions, only ...string) ([]*WispPurgeResult, error) {
		return PurgeWispsOnServer(context.Background(), "127.0.0.1", p, only, opts)
	}

	for _, tt := range []struct {
		name string
		opts WispPurgeOptions
		only []string
		want string
	}{
		{"retention too short", WispPurgeOptions{Age: time.Hour}, nil, "age"},
		{"batch too large", WispPurgeOptions{Age: 48 * time.Hour, BatchSize: MaxWispPurgeBatch + 1}, nil, "batch"},
		{"unknown database", WispPurgeOptions{Age: 48 * time.Hour}, []string{"nope"}, "nope"},
	} {
		tt.opts.Apply = true
		if _, err := run(tt.opts, tt.only...); err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: err = %v, want one naming %s", tt.name, err, tt.want)
		}
	}
	if got := len(purgeIDs(t, db, "SELECT id FROM wisps")); got != 2 {
		t.Fatalf("a refused run left %d wisps, want 2", got)
	}

	// Purging one database still honors references held in another.
	res, err := run(WispPurgeOptions{Age: 48 * time.Hour, Apply: true}, "town")
	if err != nil {
		t.Fatal(err)
	}
	if len(res) != 1 || res[0].Total() != 1 || res[0].Kept[KeptReferenced] != 1 {
		t.Errorf("results = %+v", res)
	}
	if left := purgeIDs(t, db, "SELECT id FROM wisps"); !reflect.DeepEqual(left, map[string]bool{"tracked": true}) {
		t.Errorf("remaining = %v, want tracked", left)
	}
}

// A database lacking an optional table has nothing to clean there; it is
// reported and purged, and does not stop the databases after it.
func TestPurgeWispsMissingTables(t *testing.T) {
	port := testutil.StartIsolatedDoltContainer(t)
	bare := purgeTestDB(t, port, "aaa_bare")
	full := purgeTestDB(t, port, "zzz_full")
	missing := []string{"dependencies", "wisp_comments", "wisp_events", "wisp_child_counters"}
	for _, table := range missing {
		purgeExec(t, bare, "DROP TABLE "+table)
	}
	for _, db := range []*sql.DB{bare, full} {
		purgeExec(t, db, "INSERT INTO wisps (id, status, closed_at) VALUES ('w', 'closed', NOW() - INTERVAL 30 DAY)")
	}
	p, err := strconv.Atoi(port)
	if err != nil {
		t.Fatal(err)
	}
	for _, apply := range []bool{false, true} {
		res, err := PurgeWispsOnServer(context.Background(), "127.0.0.1", p, nil, WispPurgeOptions{Age: 48 * time.Hour, Apply: apply})
		if err != nil {
			t.Fatalf("apply %v: %v", apply, err)
		}
		got := map[string]int{}
		for _, r := range res {
			got[r.Database] = r.Total()
			want := []string(nil)
			if r.Database == "aaa_bare" {
				want = missing
			}
			if !reflect.DeepEqual(r.Missing, want) {
				t.Errorf("%s: missing = %q, want %q", r.Database, r.Missing, want)
			}
		}
		if got["aaa_bare"] != 1 || got["zzz_full"] != 1 {
			t.Errorf("apply %v: purged %v, want 1 in each", apply, got)
		}
	}
}

// A wisp someone else removes after the candidates are listed is not counted.
func TestPurgeClosedWispsCountsDeletedRows(t *testing.T) {
	port := testutil.StartIsolatedDoltContainer(t)
	db := purgeTestDB(t, port, "town")
	for _, id := range []string{"a", "b", "c"} {
		purgeExec(t, db, fmt.Sprintf("INSERT INTO wisps (id, status, wisp_type, closed_at) VALUES ('%s', 'closed', 'patrol', NOW() - INTERVAL 30 DAY)", id))
	}
	checks := 0
	res, err := PurgeClosedWisps(context.Background(), db, "town", WispPurgeOptions{
		Age: time.Hour, Apply: true,
		Health: func(context.Context, *sql.DB) error {
			if checks++; checks == 2 { // listed, not yet purged
				purgeExec(t, db, "DELETE FROM wisps WHERE id = 'b'")
			}
			return nil
		},
	})
	if err != nil || !reflect.DeepEqual(res.Purged, map[string]int{"patrol": 2}) {
		t.Errorf("purged = %v, err %v; want 2 patrol", res.Purged, err)
	}
}

func TestPurgeWispsReportsSkippedDatabases(t *testing.T) {
	port := testutil.StartIsolatedDoltContainer(t)
	purgeTestDB(t, port, "town")
	purgeTestDB(t, port, "testdb_left")
	purgeTestDB(t, port, "`odd$name`")
	p, err := strconv.Atoi(port)
	if err != nil {
		t.Fatal(err)
	}
	var skipped []string
	_, err = PurgeWispsOnServer(context.Background(), "127.0.0.1", p, nil, WispPurgeOptions{
		Age: 48 * time.Hour, Skipped: func(name string) { skipped = append(skipped, name) },
	})
	sort.Strings(skipped)
	if want := []string{"odd$name", "testdb_left"}; err != nil || !reflect.DeepEqual(skipped, want) {
		t.Errorf("skipped = %q, err %v; want %q", skipped, err, want)
	}
}
