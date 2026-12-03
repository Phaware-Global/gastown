package doltserver

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"time"
)

// ErrFlattenWritersActive means the database changed while it was being
// flattened, so the flatten was abandoned.
var ErrFlattenWritersActive = errors.New("writers are active")

// ErrFlattenIntegrity means the rewritten history did not hold what main holds,
// so it was not made live.
var ErrFlattenIntegrity = errors.New("integrity")

var flattenDBNameRe = regexp.MustCompile(`^[a-zA-Z0-9_]+$`)

// FlattenOpts configures FlattenVerified.
type FlattenOpts struct {
	// Quiet is how long main must stay unchanged before the flatten starts.
	Quiet time.Duration
	// Message is the flattened commit's message.
	Message string
	// BeforeVerify and BeforeSwap are test hooks; nil in production. branch is
	// the temporary branch holding the flattened commit.
	BeforeVerify func(branch string)
	BeforeSwap   func()
}

// FlattenQuerier is the part of *sql.DB and *sql.Conn that reading a branch's
// contents needs.
type FlattenQuerier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// FlattenContents is what a branch's commit holds: a content hash of the whole
// database and a row count per table.
type FlattenContents struct {
	Hash string
	Rows map[string]int
}

// flattenState identifies what main holds: its commit and the content hashes of
// its staged and working roots. The working root includes dolt-ignored tables.
type flattenState struct {
	head, staged, working string
}

// FlattenVerified flattens a database's history to a single commit on top of
// the root commit.
//
// The flattened commit is built on a temporary branch and compared with main's
// commit there. Only a matching commit is made live, by a soft reset of main,
// which moves the branch pointer and leaves the working set alone. The flatten
// is abandoned if main changes at any point before that reset. Dolt has no
// compare-and-swap for a branch, so a commit landing between the last check and
// the reset drops out of history; its rows stay in the working set.
//
// An error means main's history was not changed, unless it says otherwise.
func FlattenVerified(ctx context.Context, db *sql.DB, dbName string, opts FlattenOpts) error {
	if !flattenDBNameRe.MatchString(dbName) {
		return fmt.Errorf("invalid database name %q: only letters, digits and underscore are allowed", dbName)
	}

	// One connection throughout: the current branch is session state.
	conn, err := db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("connection check: %w", err)
	}
	defer conn.Close()

	onMain := "USE `" + dbName + "/main`" //nolint:gosec // G202: validated name
	if _, err := conn.ExecContext(ctx, onMain); err != nil {
		return fmt.Errorf("use main: %w", err)
	}

	before, err := readFlattenState(ctx, conn)
	if err != nil {
		return err
	}
	select {
	case <-time.After(opts.Quiet):
	case <-ctx.Done():
		return ctx.Err()
	}
	if err := checkFlattenUnchanged(ctx, conn, before); err != nil {
		return err
	}

	var root string
	if err := conn.QueryRowContext(ctx,
		"SELECT commit_hash FROM `"+dbName+"`.dolt_log ORDER BY date ASC LIMIT 1", //nolint:gosec // G202: validated name
	).Scan(&root); err != nil {
		return fmt.Errorf("find root commit: %w", err)
	}

	branch := fmt.Sprintf("gt-flatten-%d", time.Now().UnixNano())
	if _, err := conn.ExecContext(ctx, "CALL DOLT_BRANCH(?, ?)", branch, before.head); err != nil {
		return fmt.Errorf("create flatten branch: %w", err)
	}
	defer func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cleanupCancel()
		// Not conn: it is unusable if a statement on it timed out.
		if _, err := db.ExecContext(cleanupCtx, "CALL DOLT_BRANCH('-D', ?)", branch); err != nil {
			fmt.Printf("  ! %s: could not delete branch %s: %v\n", dbName, branch, err)
		}
	}()

	if _, err := conn.ExecContext(ctx, "USE `"+dbName+"/"+branch+"`"); err != nil {
		return fmt.Errorf("use flatten branch: %w", err)
	}
	want, err := ReadBranchContents(ctx, conn, branch)
	if err != nil {
		return fmt.Errorf("pre-flatten contents: %w", err)
	}
	if _, err := conn.ExecContext(ctx, "CALL DOLT_RESET('--soft', ?)", root); err != nil {
		return fmt.Errorf("soft reset: %w", err)
	}
	if _, err := conn.ExecContext(ctx, "CALL DOLT_COMMIT('-Am', ?)", opts.Message); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	if opts.BeforeVerify != nil {
		opts.BeforeVerify(branch)
	}

	got, err := ReadBranchContents(ctx, conn, branch)
	if err != nil {
		return fmt.Errorf("flattened contents: %w", err)
	}
	if err := CompareFlattenContents(want, got); err != nil {
		return err
	}
	var flat string
	if err := conn.QueryRowContext(ctx, "SELECT HASHOF(?)", branch).Scan(&flat); err != nil {
		return fmt.Errorf("flattened commit hash: %w", err)
	}

	if _, err := conn.ExecContext(ctx, onMain); err != nil {
		return fmt.Errorf("use main: %w", err)
	}
	if opts.BeforeSwap != nil {
		opts.BeforeSwap()
	}
	if err := checkFlattenUnchanged(ctx, conn, before); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, "CALL DOLT_RESET('--soft', ?)", flat); err != nil {
		// A reset can apply and still report an error (lost connection).
		checkCtx, checkCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer checkCancel()
		var head string
		if headErr := db.QueryRowContext(checkCtx, "SELECT HASHOF('main')").Scan(&head); headErr != nil {
			return fmt.Errorf("swap: %w (could not read main, history state UNKNOWN: %v)", err, headErr)
		}
		if head != flat {
			return fmt.Errorf("swap: %w", err)
		}
	}
	return nil
}

// readFlattenState reads the state of main. conn must be on main.
func readFlattenState(ctx context.Context, conn *sql.Conn) (flattenState, error) {
	var s flattenState
	err := conn.QueryRowContext(ctx,
		"SELECT HASHOF('main'), DOLT_HASHOF_DB('STAGED'), DOLT_HASHOF_DB('WORKING')",
	).Scan(&s.head, &s.staged, &s.working)
	if err != nil {
		return s, fmt.Errorf("read database state: %w", err)
	}
	return s, nil
}

func checkFlattenUnchanged(ctx context.Context, conn *sql.Conn, before flattenState) error {
	now, err := readFlattenState(ctx, conn)
	if err != nil {
		return err
	}
	if now != before {
		return fmt.Errorf("%w: database changed during flatten, history left unchanged", ErrFlattenWritersActive)
	}
	return nil
}

// ReadBranchContents returns the content hash and per-table row counts of a
// branch. branch must be a name the caller controls: AS OF takes no placeholder.
func ReadBranchContents(ctx context.Context, q FlattenQuerier, branch string) (FlattenContents, error) {
	c := FlattenContents{Rows: map[string]int{}}
	if err := q.QueryRowContext(ctx, "SELECT DOLT_HASHOF_DB(?)", branch).Scan(&c.Hash); err != nil {
		return c, fmt.Errorf("content hash: %w", err)
	}

	rows, err := q.QueryContext(ctx, fmt.Sprintf("SHOW FULL TABLES AS OF '%s'", branch))
	if err != nil {
		return c, fmt.Errorf("list tables: %w", err)
	}
	defer rows.Close()
	var tables []string
	for rows.Next() {
		var name, kind string
		if err := rows.Scan(&name, &kind); err != nil {
			return c, fmt.Errorf("list tables: %w", err)
		}
		if kind == "BASE TABLE" {
			tables = append(tables, name)
		}
	}
	if err := rows.Err(); err != nil {
		return c, fmt.Errorf("list tables: %w", err)
	}

	for _, table := range tables {
		var n int
		query := fmt.Sprintf("SELECT COUNT(*) FROM `%s` AS OF '%s'", table, branch) //nolint:gosec // G201: name comes from the server's catalog
		if err := q.QueryRowContext(ctx, query).Scan(&n); err != nil {
			return c, fmt.Errorf("count %s: %w", table, err)
		}
		c.Rows[table] = n
	}
	return c, nil
}

// CompareFlattenContents reports an ErrFlattenIntegrity error unless got holds
// exactly what want holds.
func CompareFlattenContents(want, got FlattenContents) error {
	if !maps.Equal(want.Rows, got.Rows) {
		return fmt.Errorf("%w: row counts differ: before=%v flattened=%v", ErrFlattenIntegrity, want.Rows, got.Rows)
	}
	if want.Hash != got.Hash {
		return fmt.Errorf("%w: content hash differs: before=%s flattened=%s", ErrFlattenIntegrity, want.Hash, got.Hash)
	}
	return nil
}
