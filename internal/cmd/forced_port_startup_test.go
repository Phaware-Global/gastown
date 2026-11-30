package cmd

import (
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/steveyegge/gastown/internal/doltport"
)

// A malformed forced port stops a command before it runs. Guards stay able to
// block, and the emergency stop stays usable.
func TestMalformedForcedPortRefusesCommands(t *testing.T) {
	t.Setenv(doltport.ForceEnv, "not-a-port")
	for _, tc := range []struct {
		command *cobra.Command
		refused bool
	}{
		{command: doltStopCmd, refused: true},
		{command: statusCmd, refused: true},
		{command: tapGuardCmd},
		{command: estopCmd},
		{command: versionCmd},
	} {
		err := checkForcedDoltPort(tc.command)
		if (err != nil) != tc.refused {
			t.Errorf("%s: %v, want refused: %v", tc.command.CommandPath(), err, tc.refused)
		}
	}
	if err := persistentPreRun(doltStopCmd, nil); err == nil || !strings.Contains(err.Error(), doltport.ForceEnv) {
		t.Errorf("persistentPreRun = %v, want a refusal naming %s", err, doltport.ForceEnv)
	}
}
