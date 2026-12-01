package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Checkpointer implements the continuous work-checkpoint protocol
// (docs/design/remote-polecat-execution.md §9.2): every interval — and on
// shutdown — the worktree's tracked changes are committed as a DISPOSABLE
// orphan commit, the checkpoint ref is force-moved to it, and the ref is
// force-pushed to the remote (in production, the host `.repo.git` through the
// relay). The polecat branch is never touched: it advances only on the
// agent's own commits and `gt done`.
//
// Checkpoint commits are orphans (no parent) so a long session never
// accumulates an interval-granularity commit chain — each force-move leaves
// the previous checkpoint unreferenced for the host's periodic `git gc`.
// Staging is tracked-only (`git add -u` semantics, .gitignore irrelevant by
// construction): untracked trees like node_modules or build caches are never
// swept in. Untracked-but-wanted files are the design's explicit rare
// exception and are not handled here.
//
// All git operations go through HostGit: they run in a repository of the
// host's own, against a temporary index, so nothing the agent configured runs
// and the agent's repository is never written.
type Checkpointer struct {
	Worktree string // polecat worktree path
	Ref      string // checkpoint ref, e.g. refs/checkpoints/polecat/furiosa
	// GitDir is the host-owned repository checkpoints are built in, outside
	// Worktree. It holds the local checkpoint ref.
	GitDir string
	// RemoteURL is where checkpoints are pushed: a URL or an absolute path,
	// never a remote name, which the worktree's config would define.
	RemoteURL string

	// Debounce is the quiescence window: a checkpoint is taken only when the
	// worktree status is unchanged across this pause, so a half-written file
	// is not captured mid-flush. The checkpoint interval is a ceiling, not a
	// metronome — a busy worktree skips the tick. 0 disables the guard
	// (used by the final shutdown flush, which must capture what's there).
	Debounce time.Duration

	// GitTimeout bounds each local git command (default 2m). Push and
	// ls-remote are bounded only by the caller's context.
	GitTimeout time.Duration

	lastTree string // tree hash of the last checkpoint taken (skip no-ops)
}

// ValidateRemoteURL accepts the checkpoint remotes host git can push to: an
// http, https or file URL, or an absolute path. A relative path or a remote
// name would resolve to a repository the agent can write, and pushing to a
// local repository runs its hooks.
func ValidateRemoteURL(remote string) error {
	if filepath.IsAbs(remote) {
		return nil
	}
	for _, scheme := range []string{"http://", "https://", "file://"} {
		if strings.HasPrefix(remote, scheme) {
			return nil
		}
	}
	return fmt.Errorf("checkpoint remote %q must be an http, https or file URL or an absolute path", remote)
}

// open prepares the host-side repository and reads the worktree's HEAD.
func (c *Checkpointer) open(ctx context.Context) (*HostGit, error) {
	if err := ValidateRemoteURL(c.RemoteURL); err != nil {
		return nil, err
	}
	git, err := OpenHostGit(ctx, c.GitDir, c.Worktree)
	if err != nil {
		return nil, err
	}
	git.timeout = c.GitTimeout
	return git, nil
}

// buildTree snapshots the tracked worktree state (current HEAD's tree plus
// all tracked modifications/deletions) into a throwaway index and returns the
// resulting tree hash. The agent's real index and HEAD are untouched.
// Submodules stay at the commit HEAD records: looking inside one would read
// its own agent-writable config.
//
// "Tracked" means tracked in HEAD: `add -u` only updates paths HEAD already
// knows, so a NEW file the agent `git add`ed but has not yet committed
// (staged-only) is NOT captured — that is the design's documented
// untracked-but-wanted exception (§9.2), accepted so the checkpoint can never
// sweep in untracked trees. TestCheckpoint_StagedNewFileNotCaptured pins the
// boundary.
func (c *Checkpointer) buildTree(ctx context.Context, git *HostGit) (string, error) {
	// The index lives in a private 0700 temp dir: git recreates index files
	// with umask perms at whatever path GIT_INDEX_FILE names, so the
	// directory provides the isolation a shared /tmp path would lose.
	tmpDir, err := os.MkdirTemp("", "gt-checkpoint-*")
	if err != nil {
		return "", fmt.Errorf("temp index dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)
	idxEnv := []string{"GIT_INDEX_FILE=" + filepath.Join(tmpDir, "index")}

	if _, err := git.Run(ctx, idxEnv, "read-tree", git.Head()); err != nil {
		return "", err
	}
	staged, err := git.Run(ctx, idxEnv, "ls-files", "--stage", "-z")
	if err != nil {
		return "", err
	}
	var submodules []string
	for entry := range strings.SplitSeq(staged, "\x00") {
		if meta, path, ok := strings.Cut(entry, "\t"); ok && strings.HasPrefix(meta, "160000 ") {
			submodules = append(submodules, path)
		}
	}
	if len(submodules) > 0 {
		args := append([]string{"update-index", "--skip-worktree", "--"}, submodules...)
		if _, err := git.Run(ctx, idxEnv, args...); err != nil {
			return "", err
		}
	}
	if _, err := git.Run(ctx, idxEnv, "add", "-u"); err != nil {
		return "", err
	}
	return git.Run(ctx, idxEnv, "write-tree")
}

// ErrCheckpointLocal marks a checkpoint that failed on this host, before the
// remote was tried: it says nothing about whether the control plane is up.
var ErrCheckpointLocal = errors.New("checkpoint failed before reaching the remote")

func localFailure(err error) error { return fmt.Errorf("%w: %w", ErrCheckpointLocal, err) }

// Checkpoint captures the current tracked worktree state into the checkpoint
// ref and force-pushes it. Returns pushed=false with a nil error when there
// was nothing new to capture or the worktree was not quiescent.
//
// A push failure still leaves the LOCAL checkpoint ref updated — durability
// is delayed, never lost locally — and the error is returned for the
// caller's backoff/dead-man accounting (§9.6).
func (c *Checkpointer) Checkpoint(ctx context.Context) (pushed bool, err error) {
	// Guard against a misconfigured ref being parsed as a git option; the
	// argv builders also use `--` end-of-options (defense-in-depth — Ref and
	// RemoteURL come from our own flags, never from relayed input).
	if !strings.HasPrefix(c.Ref, "refs/") {
		return false, fmt.Errorf("checkpoint ref %q must start with refs/", c.Ref)
	}

	git, err := c.open(ctx)
	if err != nil {
		return false, localFailure(err)
	}
	// Every attempt writes objects, including ones that push nothing.
	defer func() {
		if cerr := git.Compact(ctx); cerr != nil {
			slog.Default().Warn("compacting the checkpoint repository", "dir", c.GitDir, "err", cerr)
		}
	}()
	tree, err := c.buildTree(ctx, git)
	if err != nil {
		return false, localFailure(err)
	}

	// Quiescence guard: the tree must be CONTENT-stable across the debounce
	// window (porcelain status is content-insensitive — a file being
	// rewritten in place shows the same " M" line before and after). If the
	// snapshot moved, the worktree is mid-flush: skip, the next tick retries.
	if c.Debounce > 0 {
		select {
		case <-time.After(c.Debounce):
		case <-ctx.Done():
			return false, ctx.Err()
		}
		again, err := c.buildTree(ctx, git)
		if err != nil {
			return false, localFailure(err)
		}
		if again != tree {
			return false, nil // busy worktree; the next tick will retry
		}
	}

	if tree == c.lastTree {
		return false, nil // nothing changed since the last checkpoint
	}

	// Orphan commit: no parent (see type comment).
	commit, err := git.Run(ctx, nil, "commit-tree", tree, "-m",
		fmt.Sprintf("checkpoint %s", time.Now().UTC().Format(time.RFC3339)))
	if err != nil {
		return false, localFailure(err)
	}
	if _, err := git.Run(ctx, nil, "update-ref", "--", c.Ref, commit); err != nil {
		return false, localFailure(err)
	}

	if _, err := git.runRemote(ctx, nil, "push", "--force", "--no-verify", "--",
		c.RemoteURL, c.Ref+":"+c.Ref); err != nil {
		// lastTree is deliberately NOT recorded on a failed push: the same
		// tree must be retried next tick until it actually lands remotely
		// (§9.6 — a push outage delays durability, it must not drop it).
		return false, fmt.Errorf("checkpoint push (local ref %s updated): %w", c.Ref, err)
	}
	c.lastTree = tree
	return true, nil
}

// Probe cheaply verifies the remote (the control plane, in production) is
// reachable — used to feed the dead-man's switch on ticks with nothing to
// push. It does not touch the worktree, so no state of the worktree can make
// a reachable control plane look lost.
func (c *Checkpointer) Probe(ctx context.Context) error {
	if err := ValidateRemoteURL(c.RemoteURL); err != nil {
		return err
	}
	dir, err := os.MkdirTemp("", "gt-probe-*")
	if err != nil {
		return fmt.Errorf("probe dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	git := &HostGit{gitDir: filepath.Join(dir, "probe.git"), timeout: c.GitTimeout}
	if err := git.init(ctx); err != nil {
		return err
	}
	_, err = git.runRemote(ctx, nil, "ls-remote", "--heads", "--", c.RemoteURL)
	return err
}

// CheckpointRefForPolecat returns the §9.2 checkpoint ref for a polecat name.
func CheckpointRefForPolecat(name string) string {
	return "refs/checkpoints/polecat/" + filepath.Base(name)
}
