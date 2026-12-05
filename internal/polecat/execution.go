package polecat

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/steveyegge/gastown/internal/config"
	"github.com/steveyegge/gastown/internal/execution"
	"github.com/steveyegge/gastown/internal/lock"

	// Register the execution providers. LocalBackend self-registers inside
	// internal/execution; remote providers live in their own packages and
	// must be blank-imported so their init() runs before ForConfig resolves
	// a rig's backend. Add each new provider here.
	_ "github.com/steveyegge/gastown/internal/socket"
)

// releaseWorkerTimeout bounds releaseWorker, which waits for the agent to exit
// and for the worker's final checkpoint flush.
const releaseWorkerTimeout = 2 * time.Minute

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
// Provision may have reattached to an earlier session, so this is a Release:
// a worker holding unsaved work keeps it. Start may have only just killed the
// pane, so a busy worker is asked again while the agent exits.
func (r *remoteProvision) teardown() {
	if r == nil || r.backend == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	releaseAfterFailedStart(ctx, r.backend, r.ep)
}

func releaseAfterFailedStart(ctx context.Context, backend execution.Backend, ep execution.Endpoint) {
	if err := execution.ReleaseWhenIdle(ctx, backend, ep); err != nil {
		fmt.Fprintf(os.Stderr, "Warning: releasing remote worker after failed session start: %v\n", err)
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
		releaseAfterFailedStart(ctx, backend, ep)
		return nil, fmt.Errorf("wrapping command for backend %s: %w", execCfg.BackendName(), err)
	}
	if len(wrapped) == 0 {
		releaseAfterFailedStart(ctx, backend, ep)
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

// lockWorkerSession serializes, across processes on this host, creating and
// releasing a polecat's worker session. Start provisions the worker before the
// pane exists, so without it a concurrent StopAndRelease would end the session
// that the pane is about to attach to.
func (m *SessionManager) lockWorkerSession(polecatName string) (func(), error) {
	dir := filepath.Join(m.rig.Path, ".runtime", "locks")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("creating lock dir: %w", err)
	}
	name := strings.ReplaceAll(polecatName, "/", "_")
	unlock, err := lock.FlockAcquire(filepath.Join(dir, "worker-session-"+name+".lock"))
	if err != nil {
		return nil, fmt.Errorf("locking the worker session of %s: %w", polecatName, err)
	}
	return unlock, nil
}

// teardownFailedStart is prov.teardown for a Start that no longer holds the
// worker-session lock. It takes it again, and leaves the worker alone if a pane
// exists: a later Start is then attached to that session.
func (m *SessionManager) teardownFailedStart(prov *remoteProvision, polecatName, sessionID string) {
	unlock, err := m.lockWorkerSession(polecatName)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Warning: keeping remote worker after failed session start: %v\n", err)
		return
	}
	defer unlock()
	if running, err := m.tmux.HasSession(sessionID); err == nil && running {
		return
	}
	prov.teardown()
}

// releaseWorker ends the polecat's sessions on the rig's remote worker, which
// frees their slots, and reports how many it ended. A local rig has none.
//
// A worker holds a slot until its session is torn down: ending the host pane,
// or the agent exiting, does not do that. A session whose worktree holds
// unsaved work is kept, and reported as an error.
func (m *SessionManager) releaseWorker(polecatName string) (int, error) {
	cfg := rigExecutionConfig(m.rig.Path)
	if !cfg.IsRemote() {
		return 0, nil
	}
	backend, err := execution.ForConfig(cfg)
	if err != nil {
		return 0, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), releaseWorkerTimeout)
	defer cancel()
	tags := execution.IdentityTags{Rig: m.rig.Name, Polecat: polecatName}
	eps, err := backend.Discover(ctx, tags)
	if err != nil {
		return 0, fmt.Errorf("finding the worker session: %w", err)
	}
	released := 0
	var errs []error
	for _, ep := range eps {
		// The session can end by itself or through the daemon after Discover,
		// so a failed release of a session no longer listed has its slot free.
		if err := execution.ReleaseWhenIdle(ctx, backend, ep); err != nil && !sessionGone(ctx, backend, tags, ep.ID) {
			errs = append(errs, fmt.Errorf("releasing worker session %s: %w", ep.ID, err))
			continue
		}
		released++
	}
	return released, errors.Join(errs...)
}

// sessionGone reports whether the worker answers and no longer lists id.
func sessionGone(ctx context.Context, backend execution.Backend, tags execution.IdentityTags, id string) bool {
	eps, err := backend.Discover(ctx, tags)
	return err == nil && !slices.ContainsFunc(eps, func(ep execution.Endpoint) bool { return ep.ID == id })
}

// StopResult says what StopAndRelease ended.
type StopResult struct {
	HostStopped bool // a host session was running and was stopped
	Released    int  // worker sessions ended
}

// StopAndRelease is Stop for a polecat that is not about to be restarted: it
// also ends the polecat's remote worker session, after the worker's final
// checkpoint, unless that would lose unsaved work. Restart must use Stop, so
// that Start reattaches to the session and its worktree.
//
// With no host session, it succeeds if there was a worker session to end and
// returns an error wrapping ErrSessionNotFound if there was not. An error
// releasing the worker is returned even though the host session is already
// stopped. The result is meaningful alongside an error.
func (m *SessionManager) StopAndRelease(polecatName string, force bool) (StopResult, error) {
	var res StopResult
	remote := rigExecutionConfig(m.rig.Path).IsRemote()
	if remote {
		// Held across the pane stop too, so a Start in progress finishes
		// creating its pane before this looks for one.
		unlock, err := m.lockWorkerSession(polecatName)
		if err != nil {
			return res, err
		}
		defer unlock()
	}
	stopErr := m.Stop(polecatName, force)
	if stopErr != nil && !errors.Is(stopErr, ErrSessionNotFound) {
		return res, stopErr // the pane may still be up: leave its worker session alone
	}
	res.HostStopped = stopErr == nil
	released, err := m.releaseWorker(polecatName)
	res.Released = released
	if err != nil {
		if res.HostStopped {
			return res, fmt.Errorf("host session stopped, but the worker slot was not released (the daemon retries once the session has stayed without a host pane): %w", err)
		}
		return res, fmt.Errorf("no host session, and the worker slot was not released: %w", err)
	}
	if res.HostStopped || released > 0 {
		return res, nil
	}
	if remote {
		return res, fmt.Errorf("%w on this host, and the worker lists none to release", stopErr)
	}
	return res, stopErr
}
