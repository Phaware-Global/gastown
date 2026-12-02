package cmd

import (
	"context"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/spf13/cobra"
)

var tapGuardDoltStartCmd = &cobra.Command{
	Use:   "dolt-start",
	Short: "Block agents from starting a Dolt server themselves",
	Long: `Block 'bd dolt start' and 'dolt sql-server' in Gas Town agent sessions.

Both bind the shared Dolt port (3307) to whatever store the agent's current
directory points at. From an agent's own directory that is an empty store, so
every other agent then reads empty data until the canonical server reclaims the
port. Gas Town owns the server: agents check it with 'gt dolt status' and
escalate when it is down.

Reads the tool input from stdin in the Claude Code hook protocol. The opencode
plugin (used by the deacon and dogs) pipes the same JSON in from its
tool.execute.before hook, since opencode sessions do not run Claude hooks.

Exit codes:
  0 - Operation allowed
  2 - Operation BLOCKED`,
	RunE: runTapGuardDoltStart,
}

func init() {
	tapGuardCmd.AddCommand(tapGuardDoltStartCmd)
}

func runTapGuardDoltStart(cmd *cobra.Command, args []string) error {
	if !isGasTownAgentContext() {
		return nil
	}
	input, err := io.ReadAll(os.Stdin)
	if err != nil {
		return nil // fail open
	}
	command := extractCommand(input)
	if command == "" {
		return nil
	}
	reason, ok := matchesDoltServerStartWithin(command, doltStartMatchBudget)
	if !ok {
		fmt.Fprintf(os.Stderr, "[gastown] dolt-start guard timed out after %v (command allowed)\n", doltStartMatchBudget)
		return nil
	}
	if reason != "" {
		printDoltStartBlock(reason, command)
		return NewSilentExit(2)
	}
	return nil
}

// doltStartMatchBudget bounds the matcher so a guard bug can never freeze an
// agent: this guard runs in front of every agent command. The parse is linear,
// so real input finishes in microseconds; a matcher that overruns fails open,
// like the guard's other error paths, with a warning on stderr.
const doltStartMatchBudget = 200 * time.Millisecond

// matchesDoltServerStartWithin runs matchDoltServerStart for at most budget.
func matchesDoltServerStartWithin(command string, budget time.Duration) (reason string, ok bool) {
	return judgeWithin(budget, func(ctx context.Context) string {
		return matchDoltServerStart(ctx, command)
	})
}

// judgeWithin runs match, which must stop soon after its context ends, and
// gives its verdict. ok is false when budget ran out first: no verdict.
func judgeWithin(budget time.Duration, match func(context.Context) string) (reason string, ok bool) {
	ctx, cancel := context.WithTimeout(context.Background(), budget)
	defer cancel()
	done := make(chan string, 1)
	go func() { done <- match(ctx) }()
	select {
	case reason = <-done:
		// A matcher that stopped because the budget ended has no verdict.
		return reason, ctx.Err() == nil || reason != ""
	case <-ctx.Done():
		return "", false
	}
}

// matchesDoltServerStart returns why command starts a Dolt server, or "".
func matchesDoltServerStart(command string) string {
	return matchDoltServerStart(context.Background(), command)
}

func printDoltStartBlock(reason, originalCommand string) {
	fmt.Fprintln(os.Stderr, "")
	fmt.Fprintln(os.Stderr, "╔══════════════════════════════════════════════════════════════════╗")
	fmt.Fprintln(os.Stderr, "║  ❌ STARTING A DOLT SERVER IS BLOCKED                            ║")
	fmt.Fprintln(os.Stderr, "╠══════════════════════════════════════════════════════════════════╣")
	fmt.Fprintf(os.Stderr, "║  Command: %-53s ║\n", truncateStr(originalCommand, 53))
	fmt.Fprintf(os.Stderr, "║  Reason:  %-53s ║\n", truncateStr(reason, 53))
	fmt.Fprintln(os.Stderr, "║                                                                  ║")
	fmt.Fprintln(os.Stderr, "║  Gas Town owns the Dolt server. Check it with: gt dolt status    ║")
	fmt.Fprintln(os.Stderr, "║  If it is down, escalate; do not start one from your own cwd:    ║")
	fmt.Fprintln(os.Stderr, "║    gt escalate -s HIGH \"Dolt: server unreachable\"                ║")
	fmt.Fprintln(os.Stderr, "║  (an operator restarts it with: gt dolt start)                   ║")
	fmt.Fprintln(os.Stderr, "╚══════════════════════════════════════════════════════════════════╝")
	fmt.Fprintln(os.Stderr, "")
}
