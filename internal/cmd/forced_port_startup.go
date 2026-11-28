package cmd

import (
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
// names no port.
func checkForcedDoltPort(cmd *cobra.Command) error {
	if isCommandOrAncestorExempt(cmd, forcedPortExemptCommands) {
		return nil
	}
	return doltport.Check()
}
