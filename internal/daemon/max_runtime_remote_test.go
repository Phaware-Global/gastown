package daemon

import (
	"context"
	"testing"
	"time"

	agentconfig "github.com/steveyegge/gastown/internal/config"
	"github.com/steveyegge/gastown/internal/execution"
	"github.com/steveyegge/gastown/internal/tmux"
)

// killBackend records how the daemon ended worker sessions.
type killBackend struct {
	execution.LocalBackend
	releaseErrs []error // answered in order, then nil
	released    int
	tornDown    int
}

func (b *killBackend) Discover(context.Context, execution.IdentityTags) ([]execution.Endpoint, error) {
	return []execution.Endpoint{{ID: "w1"}}, nil
}

func (b *killBackend) Release(context.Context, execution.Endpoint) error {
	b.released++
	if b.released <= len(b.releaseErrs) {
		return b.releaseErrs[b.released-1]
	}
	return nil
}

func (b *killBackend) Teardown(context.Context, execution.Endpoint) error {
	b.tornDown++
	return nil
}

var killed = &killBackend{}

func init() {
	execution.Register("killtest", func(*agentconfig.ExecutionConfig) (execution.Backend, error) {
		return killed, nil
	})
}

// A polecat killed for max_runtime or idleness must not take unsaved work on
// its worker with it. Its agent takes a moment to exit after the pane, so a
// busy answer is asked again.
func TestKillIdlePolecat_ReleasesRemoteSession(t *testing.T) {
	for name, tc := range map[string]struct {
		errs []error
		want int
	}{
		"kept for unsaved work": {[]error{execution.ErrUnsavedWork}, 1},
		"agent still exiting":   {[]error{execution.ErrBusy}, 2},
	} {
		t.Run(name, func(t *testing.T) {
			d, logBuf := panelessTestDaemon()
			d.config = &Config{TownRoot: t.TempDir()}
			d.tmux = tmux.NewTmuxWithSocket("gt-test-no-such-server")
			settings := agentconfig.NewRigSettings()
			settings.Execution = &agentconfig.ExecutionConfig{Backend: "killtest"}
			path := agentconfig.RigSettingsPath(d.config.TownRoot + "/myr")
			if err := agentconfig.SaveRigSettings(path, settings); err != nil {
				t.Fatal(err)
			}
			*killed = killBackend{releaseErrs: tc.errs}

			d.killIdlePolecat("myr", "slotcat", "gt-test-slotcat", time.Hour, time.Minute, "max-runtime-exceeded")

			if killed.tornDown != 0 || killed.released != tc.want {
				t.Errorf("tornDown = %d, released = %d, want 0 and %d; log:\n%s", killed.tornDown, killed.released, tc.want, logBuf)
			}
		})
	}
}
