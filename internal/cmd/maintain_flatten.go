package cmd

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"time"

	"github.com/steveyegge/gastown/internal/doltserver"
)

const (
	// maintainFlattenTimeout bounds one database's whole flatten.
	maintainFlattenTimeout = 5 * time.Minute
	// maintainFlattenQuiet is how long a database must stay unchanged before a
	// flatten is attempted.
	maintainFlattenQuiet = 5 * time.Second
)

// errMaintainWritersActive means the database changed while it was being
// flattened, so the flatten was abandoned.
var errMaintainWritersActive = errors.New("writers are active")

// errMaintainIntegrity means the flattened commit did not match main's, so it
// was not made live.
var errMaintainIntegrity = errors.New("integrity")

type maintainFlattenOpts struct {
	quiet time.Duration
	// beforeVerify and beforeSwap are test hooks; nil in production. branch is
	// the temporary branch holding the flattened commit.
	beforeVerify func(branch string)
	beforeSwap   func()
}

// maintainDBState identifies what main holds: its commit and the content
// hashes of its staged and working roots. The working root includes
// dolt-ignored tables.
type maintainDBState struct {
	head, staged, working string
}

// maintainContents is what a branch's commit holds.
type maintainContents struct {
	hash string
	rows map[string]int
}

// maintainFlattenDB flattens a database's history to a single commit on top of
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
func maintainFlattenDB(config *doltserver.Config, dbName string, opts maintainFlattenOpts) error {
	quoted, err := maintainQuoteDBName(dbName)
	if err != nil {
		return err
	}
	db, err := maintainOpenDBWithReadTimeout(config, dbName, maintainFlattenTimeout.String())
	if err != nil {
		return err
	}
	defer db.Close()

	ctx, cancel := context.WithTimeout(context.Background(), maintainFlattenTimeout)
	defer cancel()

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

	before, err := maintainReadState(ctx, conn)
	if err != nil {
		return err
	}
	select {
	case <-time.After(opts.quiet):
	case <-ctx.Done():
		return ctx.Err()
	}
	if err := maintainCheckUnchanged(ctx, conn, before); err != nil {
		return err
	}

	var root string
	if err := conn.QueryRowContext(ctx,
		fmt.Sprintf("SELECT commit_hash FROM %s.dolt_log ORDER BY date ASC LIMIT 1", quoted), //nolint:gosec // G201: validated name
	).Scan(&root); err != nil {
		return fmt.Errorf("find root commit: %w", err)
	}

	branch := fmt.Sprintf("gt-flatten-%d", time.Now().UnixNano())
	if _, err := conn.ExecContext(ctx, "CALL DOLT_BRANCH(?, ?)", branch, before.head); err != nil {
		return fmt.Errorf("create flatten branch: %w", err)
	}
	defer func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), maintainQueryTimeout)
		defer cleanupCancel()
		// Not conn: it is unusable if a statement on it timed out.
		if _, err := db.ExecContext(cleanupCtx, "CALL DOLT_BRANCH('-D', ?)", branch); err != nil {
			fmt.Printf("  ! %s: could not delete branch %s: %v\n", dbName, branch, err)
		}
	}()

	if _, err := conn.ExecContext(ctx, "USE `"+dbName+"/"+branch+"`"); err != nil {
		return fmt.Errorf("use flatten branch: %w", err)
	}
	want, err := maintainReadContents(ctx, conn, branch)
	if err != nil {
		return fmt.Errorf("pre-flatten contents: %w", err)
	}
	if _, err := conn.ExecContext(ctx, "CALL DOLT_RESET('--soft', ?)", root); err != nil {
		return fmt.Errorf("soft reset: %w", err)
	}
	if _, err := conn.ExecContext(ctx, "CALL DOLT_COMMIT('-Am', ?)", fmt.Sprintf("maintain: flatten %s history", dbName)); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	if opts.beforeVerify != nil {
		opts.beforeVerify(branch)
	}

	got, err := maintainReadContents(ctx, conn, branch)
	if err != nil {
		return fmt.Errorf("flattened contents: %w", err)
	}
	if err := maintainCompareContents(want, got); err != nil {
		return err
	}
	var flat string
	if err := conn.QueryRowContext(ctx, "SELECT HASHOF(?)", branch).Scan(&flat); err != nil {
		return fmt.Errorf("flattened commit hash: %w", err)
	}

	if _, err := conn.ExecContext(ctx, onMain); err != nil {
		return fmt.Errorf("use main: %w", err)
	}
	if opts.beforeSwap != nil {
		opts.beforeSwap()
	}
	if err := maintainCheckUnchanged(ctx, conn, before); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, "CALL DOLT_RESET('--soft', ?)", flat); err != nil {
		// A reset can apply and still report an error (lost connection).
		checkCtx, checkCancel := context.WithTimeout(context.Background(), maintainQueryTimeout)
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

// maintainReadState reads the state of main. conn must be on main.
func maintainReadState(ctx context.Context, conn *sql.Conn) (maintainDBState, error) {
	var s maintainDBState
	err := conn.QueryRowContext(ctx,
		"SELECT HASHOF('main'), DOLT_HASHOF_DB('STAGED'), DOLT_HASHOF_DB('WORKING')",
	).Scan(&s.head, &s.staged, &s.working)
	if err != nil {
		return s, fmt.Errorf("read database state: %w", err)
	}
	return s, nil
}

func maintainCheckUnchanged(ctx context.Context, conn *sql.Conn, before maintainDBState) error {
	now, err := maintainReadState(ctx, conn)
	if err != nil {
		return err
	}
	if now != before {
		return fmt.Errorf("%w: database changed during flatten, history left unchanged", errMaintainWritersActive)
	}
	return nil
}

// maintainReadContents returns the content hash and per-table row counts of a
// branch.
func maintainReadContents(ctx context.Context, conn *sql.Conn, branch string) (maintainContents, error) {
	c := maintainContents{rows: map[string]int{}}
	if err := conn.QueryRowContext(ctx, "SELECT DOLT_HASHOF_DB(?)", branch).Scan(&c.hash); err != nil {
		return c, fmt.Errorf("content hash: %w", err)
	}

	// branch is generated by maintainFlattenDB; AS OF takes no placeholder.
	rows, err := conn.QueryContext(ctx, fmt.Sprintf("SHOW FULL TABLES AS OF '%s'", branch))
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
		if err := conn.QueryRowContext(ctx, query).Scan(&n); err != nil {
			return c, fmt.Errorf("count %s: %w", table, err)
		}
		c.rows[table] = n
	}
	return c, nil
}

func maintainCompareContents(want, got maintainContents) error {
	if !maps.Equal(want.rows, got.rows) {
		return fmt.Errorf("%w: row counts differ: before=%v flattened=%v", errMaintainIntegrity, want.rows, got.rows)
	}
	if want.hash != got.hash {
		return fmt.Errorf("%w: content hash differs: before=%s flattened=%s", errMaintainIntegrity, want.hash, got.hash)
	}
	return nil
}
