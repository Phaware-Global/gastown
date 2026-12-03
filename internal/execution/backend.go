// Package execution defines the pluggable per-rig execution backend that
// decides where a polecat's agent process runs (docs/design/
// remote-polecat-execution.md §5). The local backend preserves today's
// on-host behavior; remote providers (EC2, socket) implement the same
// interface in their own packages and register themselves.
package execution

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/steveyegge/gastown/internal/config"
)

// IdentityTags is the polecat identity a backend records on provider-side
// resources at Provision so endpoints are re-discoverable after a daemon
// restart (design §5 "Endpoint discovery").
type IdentityTags struct {
	Rig     string
	Polecat string
	Session string
}

// Endpoint is the handle the daemon uses for WrapCommand/Teardown. It MUST be
// reconstructable from provider-side state via Discover, never only from
// daemon memory.
type Endpoint struct {
	Backend  string       // backend name that owns this endpoint
	ID       string       // provider-specific handle (instance ID, session ID, ...)
	Address  string       // provider-specific address, if any
	Identity IdentityTags // identity recorded provider-side at Provision
}

// PolecatSpec carries the resolved per-rig execution config and the polecat
// identity, so backends are config-driven, not hard-coded.
type PolecatSpec struct {
	Rig     string
	Polecat string
	Session string
	// Branch is the polecat's work branch in the host rig repo. The remote
	// worktree is checked out on it so the agent's commits land where gt done
	// looks for them. Empty leaves the worktree on the clone's default branch.
	Branch string
	// Files are host files the agent argv names by path (the agent's settings
	// file), keyed by that host path. A remote backend delivers the content
	// and points the argv at its copy. Never secrets: this crosses the wire.
	Files  map[string]string
	Config *config.ExecutionConfig // shared fields + opaque provider extension
}

// Identity returns the spec's identity as tags for provider-side recording.
func (s PolecatSpec) Identity() IdentityTags {
	return IdentityTags{Rig: s.Rig, Polecat: s.Polecat, Session: s.Session}
}

// Backend is the per-rig execution provider (design §5).
//
// Success is never derived from the exit code of the argv WrapCommand
// returns: completion is the agent calling gt done, and crashes are caught by
// stale-heartbeat liveness. Providers' exec channels are not required to
// propagate remote exit status.
type Backend interface {
	// Provision acquires the execution environment and blocks until the agent
	// can be launched into it. Idempotent for resume: if a live worker already
	// exists for this identity, reattach instead of acquiring a new one.
	Provision(ctx context.Context, spec PolecatSpec) (Endpoint, error)

	// WrapCommand takes the fully-resolved agent argv and session env and
	// returns the complete argv the daemon should exec on the orchestrator
	// host to launch the agent. The backend controls the entire structure —
	// it does not merely prepend a prefix — and is responsible for landing
	// argv and env in the remote process by whatever mechanism its launcher
	// requires (design §7.4).
	//
	// The returned argv is rendered into a host tmux command line and is
	// visible in host process listings. Secret env (LLM keys, registry creds,
	// the proxy key) MUST therefore be delivered out-of-band worker-side
	// (design §7.1–7.2, §7.4), never folded into the returned argv. Only
	// non-secret session env may travel in the launcher payload.
	WrapCommand(ep Endpoint, agentArgv []string, env map[string]string) ([]string, error)

	// Teardown releases the environment: destroy the sandbox, or end the
	// session on a persistent worker. It does not look for unsaved work, so
	// automatic and routine stop paths use Release.
	Teardown(ctx context.Context, ep Endpoint) error

	// Release tears down an environment, but only when nothing would be lost. It returns an error wrapping ErrUnsavedWork,
	// leaving the environment as it was, when it holds untracked files,
	// uncommitted changes or unpushed commits. Any other error also leaves the
	// caller free to retry: a backend that cannot tell must not destroy.
	Release(ctx context.Context, ep Endpoint) error

	// Discover re-finds live endpoints from provider-side state by identity,
	// so the daemon can reattach after a restart and the reaper can sweep
	// orphans. Empty filter fields match everything.
	Discover(ctx context.Context, filter IdentityTags) ([]Endpoint, error)
}

// ErrUnsavedWork marks a Release refused because tearing the environment down
// would destroy work.
var ErrUnsavedWork = errors.New("environment holds unsaved work")

// ErrOrphanedUnsavedWork is ErrUnsavedWork for an environment that cannot be
// reattached: provisioning it again replaces the worktree that holds the work.
var ErrOrphanedUnsavedWork = fmt.Errorf("%w and is orphaned", ErrUnsavedWork)

// ErrBusy marks a Release refused for now: the environment's agent is still
// running, or its session is changing.
var ErrBusy = errors.New("environment is busy")

// busyRetryDelay is the wait between ReleaseWhenIdle's attempts.
const busyRetryDelay = time.Second

// busyRetries covers the grace a worker gives a stopping agent.
const busyRetries = 15

// ReleaseWhenIdle is Release for a caller that has just stopped the agent's
// host pane.
func ReleaseWhenIdle(ctx context.Context, b Backend, ep Endpoint) error {
	return RetryBusy(ctx, func() error { return b.Release(ctx, ep) })
}

// RetryBusy runs release, which follows an agent being stopped: the agent takes
// a moment to exit, so ErrBusy is asked again for a while, within ctx.
func RetryBusy(ctx context.Context, release func() error) error {
	for attempt := 0; ; attempt++ {
		err := release()
		if !errors.Is(err, ErrBusy) || attempt == busyRetries {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(busyRetryDelay):
		}
	}
}

// ErrReleaseUnsupported marks a Release the backend's far side is too old to
// perform. Retrying cannot succeed until it is upgraded.
var ErrReleaseUnsupported = errors.New("release is not supported")

// Factory constructs a backend from a rig's execution config (which includes
// the provider's opaque extension via cfg.ProviderExtension()).
type Factory func(cfg *config.ExecutionConfig) (Backend, error)

var (
	registryMu sync.RWMutex
	registry   = map[string]Factory{}
)

// Register makes a backend available under the given config backend name.
// Provider packages call this from init(). Panics on duplicate registration
// (a wiring bug, not a runtime condition).
func Register(name string, f Factory) {
	registryMu.Lock()
	defer registryMu.Unlock()
	if _, dup := registry[name]; dup {
		panic(fmt.Sprintf("execution: backend %q registered twice", name))
	}
	registry[name] = f
}

// ForConfig resolves the backend for a rig's execution config. A nil config
// (or backend "local") yields the local backend.
func ForConfig(cfg *config.ExecutionConfig) (Backend, error) {
	name := cfg.BackendName()
	registryMu.RLock()
	f, ok := registry[name]
	registryMu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("execution: unknown backend %q (registered: %v)", name, registeredNames())
	}
	return f(cfg)
}

func registeredNames() []string {
	registryMu.RLock()
	defer registryMu.RUnlock()
	names := make([]string, 0, len(registry))
	for n := range registry {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}
