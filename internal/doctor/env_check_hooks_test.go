package doctor

import (
	"os"
	"strings"
	"testing"

	"github.com/steveyegge/gastown/internal/config"
	"github.com/steveyegge/gastown/internal/githooks"
)

func TestEnvCheckNeverWritesTrustedHooks(t *testing.T) {
	for _, installed := range []bool{false, true} {
		t.Run(map[bool]string{true: "installed", false: "missing"}[installed], func(t *testing.T) {
			t.Setenv("GIT_CONFIG_COUNT", "0")
			setupEnvTestRegistry(t)
			town := t.TempDir()
			dir := githooks.Dir(town)
			if installed {
				if _, err := githooks.Install(town); err != nil {
					t.Fatal(err)
				}
			}
			check := NewEnvVarsCheckWithReader(&mockEnvReader{
				sessions:    []string{"mr-refinery"},
				sessionEnvs: map[string]map[string]string{"mr-refinery": {}},
			})
			result := check.Run(&CheckContext{TownRoot: town})

			_, err := os.Stat(dir)
			if !installed && !os.IsNotExist(err) {
				t.Errorf("doctor wrote %s", dir)
			}
			reported := strings.Contains(strings.Join(result.Details, "\n"), "trusted hooks")
			if reported == installed {
				t.Errorf("trusted hooks problem reported = %v with installed = %v: %v", reported, installed, result.Details)
			}
		})
	}
}

// --fix never writes the trusted hooks directory, so the hint must not say it
// repairs it.
func TestEnvCheckHintForUntrustedHooks(t *testing.T) {
	t.Setenv("GIT_CONFIG_COUNT", "0")
	setupEnvTestRegistry(t)
	for name, tc := range map[string]struct {
		sessionEnv map[string]string
		offersFix  bool
	}{
		"hooks only":         {sessionEnv: nil},
		"hooks and env vars": {sessionEnv: map[string]string{}, offersFix: true},
	} {
		town := t.TempDir()
		env := tc.sessionEnv
		if env == nil {
			env = config.AgentEnv(config.AgentEnvConfig{Role: "refinery", Rig: "myrig", TownRoot: town, CheckOnly: true})
		}
		result := NewEnvVarsCheckWithReader(&mockEnvReader{
			sessions:    []string{"mr-refinery"},
			sessionEnvs: map[string]map[string]string{"mr-refinery": env},
		}).Run(&CheckContext{TownRoot: town})

		if result.Status != StatusWarning {
			t.Fatalf("%s: status = %v", name, result.Status)
		}
		if got := strings.Contains(result.FixHint, "gt doctor --fix"); got != tc.offersFix {
			t.Errorf("%s: FixHint = %q, offers --fix = %v, want %v", name, result.FixHint, got, tc.offersFix)
		}
		if !strings.Contains(result.FixHint, "trusted-hooks") {
			t.Errorf("%s: FixHint = %q, want it to say how the directory is repaired", name, result.FixHint)
		}
	}
}
