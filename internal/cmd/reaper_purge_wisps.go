package cmd

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/steveyegge/gastown/internal/daemon"
	"github.com/steveyegge/gastown/internal/reaper"
	"github.com/steveyegge/gastown/internal/workspace"
)

var (
	purgeWispsAge        time.Duration
	purgeWispsApply      bool
	purgeWispsBatch      int
	purgeWispsPause      time.Duration
	purgeWispsMaxLatency time.Duration
)

var reaperPurgeWispsCmd = &cobra.Command{
	Use:   "purge-wisps",
	Short: "Purge old closed wisps without enabling the reaper patrol",
	Long: `Delete wisps that have been closed longer than --age, with their labels,
comments, events and dependencies. Nothing else is touched: no mail or issues
are deleted and nothing is closed.

Kept regardless of age: open wisps, agent, merge-request and pinned wisps, and
wisps tied to an open bead by a dependency, an external reference or a hook.

Without --apply this only counts, by type. --apply deletes in batches, and stops
if a Dolt probe exceeds --max-latency; running it again continues.

--apply refuses while patrols.wisp_reaper.destructive is false. It does not need
the patrol enabled, and disabled_patrols does not stop it.

Examples:
  gt reaper purge-wisps                 # Count, all databases
  gt reaper purge-wisps --db=hq --apply # Purge one database`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		var only []string
		if reaperDB != "" {
			if only = reaperDatabaseNames(); len(only) == 0 {
				return fmt.Errorf("--db %q names no database", reaperDB)
			}
		}
		ctx := cmd.Context()
		if ctx == nil { // RunE called without cobra's Execute
			ctx = context.Background()
		}
		health := reaper.LatencyCheck(purgeWispsMaxLatency)
		if purgeWispsApply {
			townRoot, err := workspace.FindFromCwdOrError()
			if err != nil {
				return fmt.Errorf("reaper deletes refused: cannot locate the town to check the kill switch: %w", err)
			}
			health = purgeWispsKillSwitch(townRoot, health)
			// Checked before anything connects; health repeats it per batch.
			if err := daemon.CheckReaperDestructiveAllowed(townRoot); err != nil {
				return fmt.Errorf("reaper deletes refused: %w (omit --apply to preview)", err)
			}
		}
		out := cmd.OutOrStdout()
		var reported time.Time
		results, err := reaper.PurgeWispsOnServer(ctx, reaperHost, reaperPort, only, reaper.WispPurgeOptions{
			Age:       purgeWispsAge,
			Apply:     purgeWispsApply,
			BatchSize: purgeWispsBatch,
			Pause:     purgeWispsPause,
			Health:    health,
			Skipped: func(name string) {
				fmt.Fprintf(cmd.ErrOrStderr(), "skipped database %q: test or unusable name\n", name)
			},
			Progress: func(purged, candidates int) {
				if time.Since(reported) >= 10*time.Second {
					reported = time.Now()
					fmt.Fprintf(cmd.ErrOrStderr(), "purged %d of %d candidates\n", purged, candidates)
				}
			},
		})
		switch {
		case err != nil && len(results) == 0: // refused before counting anything
		case reaperJSON:
			fmt.Fprintln(out, reaper.FormatJSON(results))
		default:
			printWispPurge(out, results, purgeWispsApply)
		}
		return err
	},
}

func printWispPurge(w io.Writer, results []*reaper.WispPurgeResult, applied bool) {
	verb := "would purge"
	if applied {
		verb = "purged"
	}
	total := 0
	for _, r := range results {
		var kept []string
		for _, reason := range slices.Sorted(maps.Keys(r.Kept)) {
			kept = append(kept, fmt.Sprintf("%d %s", r.Kept[reason], reason))
		}
		fmt.Fprintf(w, "%s: %s %d wisps", r.Database, verb, r.Total())
		if len(kept) > 0 {
			fmt.Fprintf(w, " (kept: %s)", strings.Join(kept, "; "))
		}
		fmt.Fprintln(w)
		if len(r.Missing) > 0 {
			fmt.Fprintf(w, "  no table %s: nothing to clean there\n", strings.Join(r.Missing, ", "))
		}
		for _, kind := range slices.Sorted(maps.Keys(r.Purged)) {
			fmt.Fprintf(w, "  %-16s %d\n", kind, r.Purged[kind])
		}
		total += r.Total()
	}
	fmt.Fprintf(w, "Total: %s %d wisps in %d databases\n", verb, total, len(results))
	if !applied {
		fmt.Fprintln(w, "Dry run: nothing was deleted. Use --apply to delete.")
	}
}

func init() {
	flags := reaperPurgeWispsCmd.Flags()
	flags.DurationVar(&purgeWispsAge, "age", 7*24*time.Hour, "How long a wisp must have been closed (minimum 24h)")
	flags.BoolVar(&purgeWispsApply, "apply", false, "Delete; without it only count")
	flags.IntVar(&purgeWispsBatch, "batch-size", reaper.DefaultWispPurgeBatch, "Candidates per delete batch (max 1000)")
	flags.DurationVar(&purgeWispsPause, "pause", 500*time.Millisecond, "Wait between delete batches")
	flags.DurationVar(&purgeWispsMaxLatency, "max-latency", time.Second, "Stop if a Dolt probe takes longer than this")
}

// purgeWispsKillSwitch refuses once wisp_reaper.destructive is false, and
// otherwise defers to next. It reads the switch on every call.
func purgeWispsKillSwitch(townRoot string, next func(context.Context, *sql.DB) error) func(context.Context, *sql.DB) error {
	return func(ctx context.Context, db *sql.DB) error {
		if err := daemon.CheckReaperDestructiveAllowed(townRoot); err != nil {
			return fmt.Errorf("reaper deletes refused: %w (omit --apply to preview)", err)
		}
		return next(ctx, db)
	}
}
