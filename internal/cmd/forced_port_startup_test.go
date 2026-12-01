package cmd

import (
	"os"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/steveyegge/gastown/internal/doltport"
)

// forcePort sets the forced port for the rest of t. Applying it writes the
// client variables and the reaper's target into the process, so those are
// restored too; a leaked port would send later tests to a server that is not
// theirs.
func forcePort(t *testing.T, value string) {
	t.Helper()
	t.Setenv(doltport.ForceEnv, value)
	for key := range doltport.Env() {
		t.Setenv(key, os.Getenv(key))
	}
	host, port := reaperHost, reaperPort
	t.Cleanup(func() { reaperHost, reaperPort = host, port })
}

// A malformed forced port stops a command before it runs. Guards stay able to
// block, and the emergency stop stays usable.
func TestMalformedForcedPortRefusesCommands(t *testing.T) {
	forcePort(t, "not-a-port")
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
