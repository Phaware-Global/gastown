package cmd

import (
	"context"
	"fmt"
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
var errMaintainWritersActive = doltserver.ErrFlattenWritersActive

// errMaintainIntegrity means the flattened commit did not match main's, so it
// was not made live.
var errMaintainIntegrity = doltserver.ErrFlattenIntegrity

type maintainFlattenOpts struct {
	quiet time.Duration
	// beforeVerify and beforeSwap are test hooks; nil in production.
	beforeVerify func(branch string)
	beforeSwap   func()
}

// maintainFlattenDB flattens a database's history to a single commit, making it
// live only once doltserver.FlattenVerified has checked it. An error means main's
// history was not changed, unless it says otherwise.
func maintainFlattenDB(config *doltserver.Config, dbName string, opts maintainFlattenOpts) error {
	if _, err := maintainQuoteDBName(dbName); err != nil {
		return err
	}
	db, err := maintainOpenDBWithReadTimeout(config, dbName, maintainFlattenTimeout.String())
	if err != nil {
		return err
	}
	defer db.Close()

	ctx, cancel := context.WithTimeout(context.Background(), maintainFlattenTimeout)
	defer cancel()
	return doltserver.FlattenVerified(ctx, db, dbName, doltserver.FlattenOpts{
		Quiet:        opts.quiet,
		Message:      fmt.Sprintf("maintain: flatten %s history", dbName),
		BeforeVerify: opts.beforeVerify,
		BeforeSwap:   opts.beforeSwap,
	})
}
