package cmd

import (
	"fmt"

	"github.com/spf13/cobra"
	"github.com/steveyegge/gastown/internal/doltport"
)

// forcedPortExemptCommands run despite a malformed forced Dolt port. A guard
// that fails to start cannot block, and the emergency stop has to work.
var forcedPortExemptCommands = map[string]bool{
	"version":    true,
	"help":       true,
	"completion": true,
	"tap":        true,
	"estop":      true,
	"thaw":       true,
}

// checkForcedDoltPort refuses to run a command under a forced Dolt port that
// names no port, and any gt dolt subcommand but status under a forced port.
//
// Those subcommands act on the town's data directory and server, and take a port
// that does not answer to mean nothing is using the data. A forced port that
// does not answer says nothing about the town's server. The refusal is by
// default so that a new subcommand is covered without being listed.
func checkForcedDoltPort(cmd *cobra.Command) error {
	if isCommandOrAncestorExempt(cmd, forcedPortExemptCommands) {
		return nil
	}
	if err := doltport.Check(); err != nil {
		return err
	}
	if _, forced := doltport.Forced(); forced && cmd != doltStatusCmd && isDoltSubcommand(cmd) {
		return fmt.Errorf("%s is refused while %s is set: it acts on the town's Dolt data or server, which a forced port does not cover; only %s runs",
			cmd.CommandPath(), doltport.ForceEnv, doltStatusCmd.CommandPath())
	}
	return nil
}

// isDoltSubcommand reports whether cmd is below gt dolt.
func isDoltSubcommand(cmd *cobra.Command) bool {
	for parent := cmd.Parent(); parent != nil; parent = parent.Parent() {
		if parent == doltCmd {
			return true
		}
	}
	return false
}
