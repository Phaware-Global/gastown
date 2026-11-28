package doctor

import (
	"os"
	"strings"
	"testing"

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
