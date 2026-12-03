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

// checkForcedDoltPort applies a forced Dolt port to this process, and refuses
// to run a command under one that names no port or that acts on the town's
// Dolt data or server.
//
// The gt dolt subcommands and the commands in forcedPortRefusal take a port
// that does not answer to mean nothing is using the data, or stop processes the
// port says nothing about. Every gt dolt subcommand but status is refused by
// default so that a new one is covered without being listed.
func checkForcedDoltPort(cmd *cobra.Command) error {
	// Before any command, so that in-process stores and subprocesses that
	// inherit the environment go where a forced port says.
	doltport.Setenv()
	if port, forced := doltport.Forced(); forced {
		// The reaper's flags default from the environment as it was at init,
		// and agent templates pass them explicitly.
		reaperHost, reaperPort = doltport.Host, port
	}
	if isCommandOrAncestorExempt(cmd, forcedPortExemptCommands) {
		return nil
	}
	if err := doltport.Check(); err != nil {
		return err
	}
	if _, forced := doltport.Forced(); !forced {
		return nil
	}
	if cmd != doltStatusCmd && isDoltSubcommand(cmd) {
		return fmt.Errorf("%s is refused while %s is set: it acts on the town's Dolt data or server, which a forced port does not cover; only %s runs",
			cmd.CommandPath(), doltport.ForceEnv, doltStatusCmd.CommandPath())
	}
	return forcedPortRefusal(cmd)
}

// forcedPortRefusal refuses the commands outside gt dolt that start or stop the
// town's services or create, remove or rewrite its databases.
func forcedPortRefusal(cmd *cobra.Command) error {
	refused := false
	switch cmd {
	case downCmd, shutdownCmd, daemonStartCmd, daemonRunCmd, daemonStopCmd, daemonEnableSupervisorCmd,
		rigAddCmd, rigRemoveCmd, installCmd, repairCmd, maintainCmd:
		refused = true
	case upgradeCmd:
		refused = !upgradeDryRun
	case doctorCmd:
		refused = doctorFix
	}
	if !refused {
		return nil
	}
	action := cmd.CommandPath()
	if cmd == doctorCmd {
		action += " --fix"
	}
	return doltport.Refuse(action)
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
