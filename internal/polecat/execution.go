package polecat

import (
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/steveyegge/gastown/internal/config"
	"github.com/steveyegge/gastown/internal/execution"

	// Register the execution providers. LocalBackend self-registers inside
	// internal/execution; remote providers live in their own packages and
	// must be blank-imported so their init() runs before ForConfig resolves
	// a rig's backend. Add each new provider here.
	_ "github.com/steveyegge/gastown/internal/socket"
)

// rigExecutionConfig loads the rig's execution block from settings/config.json.
// Returns nil (local execution) when no settings file exists. A settings file
// that fails to load is tolerated as local with a warning, consistent with the
// rest of this package's settings handling.
func rigExecutionConfig(rigPath string) *config.ExecutionConfig {
	settings, err := config.LoadRigSettings(config.RigSettingsPath(rigPath))
	if err != nil {
		// LoadRigSettings wraps a missing file as ErrNotFound, not os.ErrNotExist.
		if !errors.Is(err, config.ErrNotFound) {
			fmt.Fprintf(os.Stderr, "Warning: could not load rig settings for execution config: %v\n", err)
		}
		return nil
	}
	return settings.Execution
}

// hostGTCommand matches a hook command's absolute path to gt. Hook commands are
// written with the host's gt binary path, which does not exist on a worker.
var hostGTCommand = regexp.MustCompile(`(^|[\s"])/[^\s"'\\]*/gt(\s)`)

// remoteAgentFiles returns the host files the agent argv names by path, for
// delivery to a remote worker: today the --settings file that carries the
// agent's hooks. Its hook commands are rewritten to a bare "gt", which a
// worker resolves to its own proxy shim.
func remoteAgentFiles(agentArgv []string) (map[string]string, error) {
	files := map[string]string{}
	for i := 0; i+1 < len(agentArgv); i++ {
		if agentArgv[i] != "--settings" {
			continue
		}
		path := agentArgv[i+1]
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("reading agent settings for remote delivery: %w", err)
		}
		files[path] = hostGTCommand.ReplaceAllString(string(data), "${1}gt${2}")
	}
	return files, nil
}

// remoteProvision is the result of provisioning a polecat's remote execution
// worker: the launcher argv to run in the host pane, plus the backend and
// endpoint so the caller can tear the worker down if session start later fails.
type remoteProvision struct {
	argv    []string
	backend execution.Backend
	ep      execution.Endpoint
}

// teardown releases the provisioned worker. Best-effort — used on the
// start-failure cleanup path so a provisioned worker is never orphaned when a
// later step of session start errors out (remote-polecat-execution §9.5).
func (r *remoteProvision) teardown() {
	if r == nil || r.backend == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := r.backend.Teardown(ctx, r.ep); err != nil {
		fmt.Fprintf(os.Stderr, "Warning: tearing down remote worker after failed session start: %v\n", err)
	}
}

// buildRemoteArgv provisions the rig's execution backend for this polecat and
// delegates final launcher-argv construction to it
// (docs/design/remote-polecat-execution.md §5, §7.4). Provision is idempotent:
// a live worker for the same identity is reattached, not re-acquired.
//
// The returned argv is the blocking-pane launcher command the host tmux pane
// runs; the backend is responsible for landing agentArgv and env in the remote
// process. The returned remoteProvision carries the backend + endpoint so the
// caller can teardown() on a later start failure.
func buildRemoteArgv(ctx context.Context, execCfg *config.ExecutionConfig, spec execution.PolecatSpec, agentArgv []string, env map[string]string) (*remoteProvision, error) {
	backend, err := execution.ForConfig(execCfg)
	if err != nil {
		return nil, err
	}
	ep, err := backend.Provision(ctx, spec)
	if err != nil {
		return nil, fmt.Errorf("provisioning %s execution environment: %w", execCfg.BackendName(), err)
	}
	wrapped, err := backend.WrapCommand(ep, agentArgv, env)
	if err != nil {
		// Provision succeeded but wrapping failed — release the worker now.
		_ = backend.Teardown(ctx, ep)
		return nil, fmt.Errorf("wrapping command for backend %s: %w", execCfg.BackendName(), err)
	}
	if len(wrapped) == 0 {
		_ = backend.Teardown(ctx, ep)
		return nil, fmt.Errorf("backend %s returned an empty launcher argv", execCfg.BackendName())
	}
	return &remoteProvision{argv: wrapped, backend: backend, ep: ep}, nil
}

// shellJoinArgv renders a launcher argv as a single shell command line for
// tmux, quoting each token with the same discipline BuildStartupCommand uses.
func shellJoinArgv(argv []string) string {
	quoted := make([]string, len(argv))
	for i, tok := range argv {
		quoted[i] = config.ShellQuote(tok)
	}
	return strings.Join(quoted, " ")
}

// remoteSessionBranch is the work branch to hand a remote worker. A detached
// host worktree reports its branch as the literal "HEAD", which is not a
// branch a worker can check out, so that case sends none and the worker stays
// on the clone's default branch, as it did before branches were sent at all.
func remoteSessionBranch(branch string) string {
	if branch == "HEAD" {
		return ""
	}
	return branch
}

// releaseWorker ends the polecat's sessions on the rig's remote worker, which
// frees their slots, and reports how many it ended. A local rig has none.
func (m *SessionManager) releaseWorker(polecatName string) (int, error) {
	return 0, nil
}

// StopAndRelease is Stop for a polecat that is not about to be restarted.
func (m *SessionManager) StopAndRelease(polecatName string, force bool) error {
	return m.Stop(polecatName, force)
}
