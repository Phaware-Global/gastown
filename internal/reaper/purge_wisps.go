package reaper

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"time"
)

// The operator purge of closed wisps, for a town that keeps the reaper patrol
// off. It only deletes wisps and the rows that hang off them.

const (
	// DefaultWispPurgeBatch is how many candidates are handled at a time.
	DefaultWispPurgeBatch = 200
	// MaxWispPurgeBatch bounds the size of one delete transaction.
	MaxWispPurgeBatch = 1000
	// MinWispPurgeAge is the shortest retention the purge accepts.
	MinWispPurgeAge = 24 * time.Hour

	wispPurgeQueryTimeout = 2 * time.Minute
)

// terminalStatusSQL lists the statuses a bead does not come back from on its
// own. A bead in any other status is open as far as the purge is concerned.
const terminalStatusSQL = "('closed', 'tombstone')"

// Why a closed wisp past its retention is kept.
const (
	KeptProtected  = "agent, merge request or pinned"
	KeptReferenced = "referenced by an open bead"
)

// WispPurgeOptions configures PurgeClosedWisps.
type WispPurgeOptions struct {
	// Age is how long a wisp must have been closed.
	Age time.Duration
	// Apply deletes. Without it the purge only counts.
	Apply     bool
	BatchSize int
	// Pause is the wait between delete batches.
	Pause time.Duration
	// Named holds the wisp ids NamedByOpenBeads collected from every database.
	Named map[string]bool
	// Health is called before each batch; an error stops the purge. Nil skips it.
	Health func(context.Context, *sql.DB) error
	// Progress, if set, is called after each delete batch with the running total.
	Progress func(purged, candidates int)
	// Skipped, if set, is told each database left out by its name.
	Skipped func(name string)
}

// optionalWispTables may be absent from a database with a wisp schema.
var optionalWispTables = []string{"dependencies", "wisp_comments", "wisp_events", "wisp_child_counters"}

// WispPurgeResult counts what a purge deleted, or would delete.
type WispPurgeResult struct {
	Database string         `json:"database"`
	Purged   map[string]int `json:"purged"` // by wisp type
	Kept     map[string]int `json:"kept"`   // by reason
	DryRun   bool           `json:"dry_run"`
	// Missing lists the tables the database lacks; there is nothing to clean
	// in them.
	Missing []string `json:"missing,omitempty"`
}

// Total is the number of wisps purged, or that would be.
func (r *WispPurgeResult) Total() int {
	total := 0
	for _, n := range r.Purged {
		total += n
	}
	return total
}

// LatencyCheck returns a health check that fails when the server takes longer
// than max to answer a trivial query.
func LatencyCheck(max time.Duration) func(context.Context, *sql.DB) error {
	return func(ctx context.Context, db *sql.DB) error {
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		var branch sql.NullString
		start := time.Now()
		if err := db.QueryRowContext(ctx, "SELECT active_branch()").Scan(&branch); err != nil {
			return fmt.Errorf("refusing to purge: dolt latency probe failed: %w", err)
		}
		if elapsed := time.Since(start); elapsed > max {
			return fmt.Errorf("refusing to purge: dolt latency %v exceeds %v", elapsed, max)
		}
		return nil
	}
}

// NamedByOpenBeads adds to named every id that an open bead in db points at by
// a reference no foreign key or same-database join can follow: an external
// dependency or a hook. Run it over every database before purging any of them.
func NamedByOpenBeads(ctx context.Context, db *sql.DB, named map[string]bool) error {
	ctx, cancel := context.WithTimeout(ctx, wispPurgeQueryTimeout)
	defer cancel()
	for _, source := range []struct{ beads, deps string }{{"issues", "dependencies"}, {"wisps", "wisp_dependencies"}} {
		for _, ref := range []struct{ table, column, query string }{
			{source.beads, "hook_bead", "SELECT hook_bead FROM {beads} WHERE hook_bead <> '' AND status NOT IN " + terminalStatusSQL},
			{source.deps, "depends_on_external", "SELECT d.depends_on_external FROM {deps} d INNER JOIN {beads} s ON s.id = d.issue_id WHERE d.depends_on_external IS NOT NULL AND s.status NOT IN " + terminalStatusSQL},
		} {
			// A database without the table or column holds no such reference.
			if ok, err := hasColumns(ctx, db, ref.table, ref.column); err != nil {
				return err
			} else if !ok {
				continue
			}
			query := strings.NewReplacer("{beads}", source.beads, "{deps}", source.deps).Replace(ref.query)
			if err := eachString(ctx, db, query, nil, func(id string) {
				// External references read "external:<project>:<id>".
				named[id[strings.LastIndex(id, ":")+1:]] = true
			}); err != nil {
				return fmt.Errorf("reading references: %w", err)
			}
		}
	}
	return nil
}

type queryer interface {
	QueryContext(context.Context, string, ...interface{}) (*sql.Rows, error)
}

func eachString(ctx context.Context, q queryer, query string, args []interface{}, fn func(string)) error {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var s sql.NullString
		if err := rows.Scan(&s); err != nil {
			return err
		}
		fn(s.String)
	}
	return rows.Err()
}

type wispCandidate struct{ id, kind string }

// PurgeClosedWisps deletes the wisps in db that have been closed for at least
// opts.Age, with their labels, comments, events and dependencies. It keeps
// agent, merge-request and pinned wisps, and any wisp tied to an open bead by a
// dependency in either direction or named in opts.Named. A partial result is
// returned along with any error.
func PurgeClosedWisps(ctx context.Context, db *sql.DB, dbName string, opts WispPurgeOptions) (*WispPurgeResult, error) {
	res := &WispPurgeResult{Database: dbName, Purged: map[string]int{}, Kept: map[string]int{}, DryRun: !opts.Apply}
	size := opts.BatchSize
	if size <= 0 || size > MaxWispPurgeBatch {
		size = DefaultWispPurgeBatch
	}
	healthy := func() error {
		if opts.Health == nil {
			return nil
		}
		return opts.Health(ctx, db)
	}
	if err := healthy(); err != nil {
		return res, err
	}
	for _, table := range optionalWispTables {
		exists, err := tableExists(ctx, db, table)
		if err != nil {
			return res, fmt.Errorf("check %s: %w", table, err)
		}
		if !exists {
			res.Missing = append(res.Missing, table)
		}
	}
	candidates, err := wispPurgeCandidates(ctx, db, time.Now().UTC().Add(-opts.Age))
	if err != nil {
		return res, fmt.Errorf("list candidates: %w", err)
	}

	var versioned int64 // rows deleted from tables Dolt keeps history of
	var purgeErr error
	for start := 0; start < len(candidates); start += size {
		if purgeErr = healthy(); purgeErr != nil {
			break
		}
		batch := candidates[start:min(start+size, len(candidates))]
		n, err := purgeWispBatch(ctx, db, batch, opts, res)
		versioned += n
		if err != nil {
			purgeErr = err
			break
		}
		if opts.Apply && opts.Progress != nil {
			opts.Progress(res.Total(), len(candidates))
		}
		if opts.Apply && start+size < len(candidates) {
			select {
			case <-ctx.Done(): // the next batch fails and ends the loop
			case <-time.After(opts.Pause):
			}
		}
	}

	// The wisp tables are dolt_ignored; dependencies is not.
	if versioned > 0 {
		if err := commitDependencies(ctx, db, res.Total()); err != nil && purgeErr == nil {
			purgeErr = err
		}
	}
	return res, purgeErr
}

func wispPurgeCandidates(ctx context.Context, db *sql.DB, cutoff time.Time) ([]wispCandidate, error) {
	ctx, cancel := context.WithTimeout(ctx, wispPurgeQueryTimeout)
	defer cancel()
	rows, err := db.QueryContext(ctx,
		"SELECT id, COALESCE(NULLIF(wisp_type, ''), issue_type) FROM wisps WHERE status = 'closed' AND closed_at < ? ORDER BY id", cutoff)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var found []wispCandidate
	for rows.Next() {
		var c wispCandidate
		if err := rows.Scan(&c.id, &c.kind); err != nil {
			return nil, err
		}
		found = append(found, c)
	}
	return found, rows.Err()
}

// keptWispQueries select, from the ids bound to each "(?)", those that must not
// be purged.
var keptWispQueries = []struct{ reason, table, query string }{
	{KeptProtected, "", "SELECT id FROM wisps WHERE id IN (?) AND (status <> 'closed' OR issue_type IN ('agent', 'merge-request') OR pinned = 1)"},
	{KeptProtected, "", "SELECT issue_id FROM wisp_labels WHERE issue_id IN (?) AND label IN ('gt:agent', 'gt:merge-request')"},
	{KeptProtected, "", "SELECT issue_id FROM labels WHERE issue_id IN (?) AND label IN ('gt:agent', 'gt:merge-request')"},
	// An open bead depends on the wisp.
	{KeptReferenced, "", "SELECT d.depends_on_wisp_id FROM wisp_dependencies d INNER JOIN wisps s ON s.id = d.issue_id WHERE d.depends_on_wisp_id IN (?) AND s.status NOT IN " + terminalStatusSQL},
	{KeptReferenced, "dependencies", "SELECT d.depends_on_wisp_id FROM dependencies d INNER JOIN issues s ON s.id = d.issue_id WHERE d.depends_on_wisp_id IN (?) AND s.status NOT IN " + terminalStatusSQL},
	// The wisp depends on an open bead, such as a finished step of a molecule
	// still running. An external parent's status is unknown, so it counts.
	{KeptReferenced, "", `SELECT d.issue_id FROM wisp_dependencies d
		LEFT JOIN wisps w ON w.id = d.depends_on_wisp_id LEFT JOIN issues i ON i.id = d.depends_on_issue_id
		WHERE d.issue_id IN (?) AND (w.status NOT IN ` + terminalStatusSQL + ` OR i.status NOT IN ` + terminalStatusSQL + `
		OR (d.type = 'parent-child' AND d.depends_on_external IS NOT NULL))`},
}

// inIDs expands each "(?)" in query to one placeholder per id.
func inIDs(query string, ids []string) (string, []interface{}) {
	list := "(" + strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",") + ")"
	var args []interface{}
	for range strings.Count(query, "(?)") {
		for _, id := range ids {
			args = append(args, id)
		}
	}
	return strings.ReplaceAll(query, "(?)", list), args
}

// purgeWispBatch counts the purgeable wisps of one batch into res and, with
// opts.Apply, deletes them in a transaction that also makes the eligibility
// check. It returns the number of versioned rows deleted.
func purgeWispBatch(ctx context.Context, db *sql.DB, batch []wispCandidate, opts WispPurgeOptions, res *WispPurgeResult) (int64, error) {
	ctx, cancel := context.WithTimeout(ctx, wispPurgeQueryTimeout)
	defer cancel()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin batch: %w", err)
	}
	defer func() { _ = tx.Rollback() }() // no-op after Commit

	ids := make([]string, len(batch))
	for i, c := range batch {
		ids[i] = c.id
	}
	kept := map[string]string{}
	for _, k := range keptWispQueries {
		if slices.Contains(res.Missing, k.table) {
			continue
		}
		query, args := inIDs(k.query, ids)
		if err := eachString(ctx, tx, query, args, func(id string) {
			if kept[id] == "" {
				kept[id] = k.reason
			}
		}); err != nil {
			return 0, fmt.Errorf("check references: %w", err)
		}
	}

	var kinds []string
	purge := map[string][]string{} // ids by wisp type
	var all []string
	reasons := map[string]int{}
	for _, c := range batch {
		switch {
		case kept[c.id] != "":
			reasons[kept[c.id]]++
		case opts.Named[c.id]:
			reasons[KeptReferenced]++
		default:
			if purge[c.kind] == nil {
				kinds = append(kinds, c.kind)
			}
			purge[c.kind] = append(purge[c.kind], c.id)
			all = append(all, c.id)
		}
	}

	var versioned int64
	counts := map[string]int{}
	for kind, ids := range purge {
		counts[kind] = len(ids) // what a dry run would purge
	}
	if opts.Apply && len(all) > 0 {
		exec := func(del string, ids []string) (int64, error) {
			query, args := inIDs(del, ids)
			result, err := tx.ExecContext(ctx, query, args...)
			if err != nil {
				return 0, fmt.Errorf("%s: %w", strings.SplitN(del, " WHERE", 2)[0], err)
			}
			return result.RowsAffected()
		}
		// Rows keyed on the wisps go first, the wisps last.
		for _, del := range []struct{ table, query string }{
			{"", "DELETE FROM wisp_labels WHERE issue_id IN (?)"},
			{"wisp_comments", "DELETE FROM wisp_comments WHERE issue_id IN (?)"},
			{"wisp_events", "DELETE FROM wisp_events WHERE issue_id IN (?)"},
			{"wisp_child_counters", "DELETE FROM wisp_child_counters WHERE parent_id IN (?)"},
			{"", "DELETE FROM wisp_dependencies WHERE issue_id IN (?)"},
			{"", "DELETE FROM wisp_dependencies WHERE depends_on_wisp_id IN (?)"},
			{"dependencies", "DELETE FROM dependencies WHERE depends_on_wisp_id IN (?)"},
		} {
			if slices.Contains(res.Missing, del.table) {
				continue
			}
			n, err := exec(del.query, all)
			if err != nil {
				return 0, err
			}
			if del.table == "dependencies" {
				versioned = n
			}
		}
		// One delete per type, so the counts are of rows this run removed.
		for _, kind := range kinds {
			n, err := exec("DELETE FROM wisps WHERE status = 'closed' AND id IN (?)", purge[kind])
			if err != nil {
				return 0, err
			}
			counts[kind] = int(n)
		}
		if err := tx.Commit(); err != nil {
			return 0, fmt.Errorf("commit batch: %w", err)
		}
	}

	for kind, n := range counts {
		if n > 0 {
			res.Purged[kind] += n
		}
	}
	for reason, n := range reasons {
		res.Kept[reason] += n
	}
	return versioned, nil
}

// commitDependencies records the dependency rows the purge removed in Dolt
// history, staging that table alone.
func commitDependencies(ctx context.Context, db *sql.DB, wisps int) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), wispPurgeQueryTimeout)
	defer cancel()
	conn, err := db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("commit dependencies: %w", err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "CALL DOLT_ADD('dependencies')"); err != nil {
		return fmt.Errorf("stage dependencies: %w", err)
	}
	msg := fmt.Sprintf("reaper: drop dependencies on %d purged wisps", wisps)
	if _, err := conn.ExecContext(ctx, "CALL DOLT_COMMIT('-m', ?)", msg); err != nil && !isNothingToCommit(err) {
		return fmt.Errorf("commit dependencies: %w", err)
	}
	return nil
}

// PurgeWispsOnServer runs PurgeClosedWisps over the named databases, or over
// every database with a wisp schema when only is empty. References are read
// from all databases first, and any that cannot be read stops the purge. The
// results gathered so far are returned along with any error.
func PurgeWispsOnServer(ctx context.Context, host string, port int, only []string, opts WispPurgeOptions) ([]*WispPurgeResult, error) {
	if opts.Age < MinWispPurgeAge {
		return nil, fmt.Errorf("age %v is under the minimum %v", opts.Age, MinWispPurgeAge)
	}
	if opts.BatchSize < 0 || opts.BatchSize > MaxWispPurgeBatch {
		return nil, fmt.Errorf("batch size %d is not between 1 and %d", opts.BatchSize, MaxWispPurgeBatch)
	}

	all, err := listDatabases(ctx, host, port, opts.Skipped)
	if err != nil {
		return nil, fmt.Errorf("list databases: %w", err)
	}
	conns := map[string]*sql.DB{}
	defer func() {
		for _, db := range conns {
			_ = db.Close()
		}
	}()
	opts.Named = map[string]bool{}
	var targets []string
	for _, name := range all {
		db, err := OpenDB(host, port, name, wispPurgeQueryTimeout, wispPurgeQueryTimeout)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		conns[name] = db
		if opts.Health != nil {
			if err := opts.Health(ctx, db); err != nil {
				return nil, fmt.Errorf("%s: %w", name, err)
			}
		}
		if err := NamedByOpenBeads(ctx, db, opts.Named); err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		ok, err := HasReaperSchema(db)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		if ok {
			targets = append(targets, name)
		}
	}
	if len(only) > 0 {
		for _, name := range only {
			if !slices.Contains(targets, name) {
				return nil, fmt.Errorf("%q is not a database with a wisp schema", name)
			}
		}
		targets = only
	}

	var results []*WispPurgeResult
	for _, name := range targets {
		res, err := PurgeClosedWisps(ctx, conns[name], name, opts)
		results = append(results, res)
		if err != nil {
			return results, fmt.Errorf("%s: %w", name, err)
		}
	}
	return results, nil
}

// listDatabases returns the server's databases, leaving out system ones, and
// test databases and unusable names, which it passes to skipped. Unlike
// DiscoverDatabases it has no fallback: a purge that missed a database could
// miss a reference.
func listDatabases(ctx context.Context, host string, port int, skipped func(string)) ([]string, error) {
	db, err := sql.Open("mysql", fmt.Sprintf("root@tcp(%s:%d)/?timeout=5s", host, port))
	if err != nil {
		return nil, err
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(ctx, DefaultQueryTimeout)
	defer cancel()
	var names []string
	err = eachString(ctx, db, "SHOW DATABASES", nil, func(name string) {
		lower := strings.ToLower(name)
		system := lower == "information_schema" || lower == "mysql"
		test := slices.ContainsFunc(testPollutionPrefixes, func(p string) bool { return strings.HasPrefix(lower, p) })
		switch {
		case system:
		case test || !validDBName.MatchString(name):
			if skipped != nil {
				skipped(name)
			}
		default:
			names = append(names, name)
		}
	})
	return names, err
}
