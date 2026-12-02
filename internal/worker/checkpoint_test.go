package worker

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// gitOut runs git in dir and returns trimmed stdout, failing the test on error.
func gitOut(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	// Isolate from the developer's global git config.
	cmd.Env = append(os.Environ(),
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t",
	)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %v: %s", args, out)
	return strings.TrimSpace(string(out))
}

// newCheckpointRepo builds a bare "host" repo and a cloned worktree with one
// committed file, returning (worktree, bare, checkpointer).
func newCheckpointRepo(t *testing.T) (string, string, *Checkpointer) {
	t.Helper()
	root := t.TempDir()
	bare := filepath.Join(root, "host.git")
	wt := filepath.Join(root, "wt")
	gitOut(t, root, "init", "--bare", bare)
	gitOut(t, root, "clone", bare, wt)
	require.NoError(t, os.WriteFile(filepath.Join(wt, "main.go"), []byte("v1\n"), 0644))
	gitOut(t, wt, "add", "main.go")
	gitOut(t, wt, "commit", "-m", "initial")
	gitOut(t, wt, "push", "origin", "HEAD")
	return wt, bare, &Checkpointer{
		Worktree:  wt,
		GitDir:    filepath.Join(root, "checkpoint.git"),
		Ref:       CheckpointRefForPolecat("furiosa"),
		RemoteURL: bare,
	}
}

func TestCheckpoint_OrphanCommitPushedBranchUntouched(t *testing.T) {
	wt, bare, c := newCheckpointRepo(t)
	branchBefore := gitOut(t, wt, "rev-parse", "HEAD")

	// Tracked modification gets captured...
	require.NoError(t, os.WriteFile(filepath.Join(wt, "main.go"), []byte("v2\n"), 0644))
	// ...but an untracked tree (node_modules-style) must NOT be swept in.
	require.NoError(t, os.MkdirAll(filepath.Join(wt, "node_modules", "x"), 0755))
	require.NoError(t, os.WriteFile(filepath.Join(wt, "node_modules", "x", "big.js"), []byte("junk"), 0644))

	pushed, err := c.Checkpoint(context.Background())
	require.NoError(t, err)
	assert.True(t, pushed)

	ref := c.Ref
	sha := gitOut(t, bare, "rev-parse", ref)

	// Orphan: no parents.
	parents := gitOut(t, bare, "log", "-1", "--format=%P", sha)
	assert.Empty(t, parents, "checkpoint commit must be an orphan")

	// Contains the tracked change, not the untracked tree.
	files := gitOut(t, bare, "ls-tree", "-r", "--name-only", sha)
	assert.Contains(t, files, "main.go")
	assert.NotContains(t, files, "node_modules")
	content := gitOut(t, bare, "show", sha+":main.go")
	assert.Equal(t, "v2", content)

	// Branch, HEAD, and the agent's index are untouched.
	assert.Equal(t, branchBefore, gitOut(t, wt, "rev-parse", "HEAD"))
	staged := gitOut(t, wt, "diff", "--cached", "--name-only")
	assert.Empty(t, staged, "the agent's real index must not be disturbed")
}

func TestCheckpoint_ForceMovesRefAndSkipsNoops(t *testing.T) {
	wt, bare, c := newCheckpointRepo(t)

	require.NoError(t, os.WriteFile(filepath.Join(wt, "main.go"), []byte("v2\n"), 0644))
	pushed, err := c.Checkpoint(context.Background())
	require.NoError(t, err)
	require.True(t, pushed)
	first := gitOut(t, bare, "rev-parse", c.Ref)

	// No changes → no new checkpoint, no error.
	pushed, err = c.Checkpoint(context.Background())
	require.NoError(t, err)
	assert.False(t, pushed)
	assert.Equal(t, first, gitOut(t, bare, "rev-parse", c.Ref))

	// New change → ref force-moves to a fresh orphan; the old commit is left
	// unreferenced (reclaimable by gc), not chained.
	require.NoError(t, os.WriteFile(filepath.Join(wt, "main.go"), []byte("v3\n"), 0644))
	pushed, err = c.Checkpoint(context.Background())
	require.NoError(t, err)
	require.True(t, pushed)
	second := gitOut(t, bare, "rev-parse", c.Ref)
	assert.NotEqual(t, first, second)
	assert.Empty(t, gitOut(t, bare, "log", "-1", "--format=%P", second))
}

func TestCheckpoint_SkipsWhenNotQuiescent(t *testing.T) {
	wt, _, c := newCheckpointRepo(t)
	c.Debounce = 300 * time.Millisecond

	require.NoError(t, os.WriteFile(filepath.Join(wt, "main.go"), []byte("v2\n"), 0644))
	// Keep the worktree churning during the debounce window.
	stop := make(chan struct{})
	go func() {
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			case <-time.After(50 * time.Millisecond):
				_ = os.WriteFile(filepath.Join(wt, "main.go"), []byte(strings.Repeat("x", i+1)), 0644)
			}
		}
	}()
	pushed, err := c.Checkpoint(context.Background())
	close(stop)
	require.NoError(t, err)
	assert.False(t, pushed, "a churning worktree must be skipped, not captured mid-flush")
}

func TestCheckpoint_PushFailureKeepsLocalRef(t *testing.T) {
	wt, bare, c := newCheckpointRepo(t)
	// Break the remote.
	c.RemoteURL = filepath.Join(t.TempDir(), "missing.git")

	require.NoError(t, os.WriteFile(filepath.Join(wt, "main.go"), []byte("v2\n"), 0644))
	pushed, err := c.Checkpoint(context.Background())
	require.Error(t, err)
	assert.False(t, pushed)

	// The LOCAL checkpoint ref still holds the work (durability delayed, not
	// lost).
	sha := gitOut(t, c.GitDir, "rev-parse", c.Ref)
	assert.Equal(t, "v2", gitOut(t, c.GitDir, "show", sha+":main.go"))

	// Restore the remote: the SAME tree must be retried and land — a failed
	// push must not mark the tree as already checkpointed (§9.6).
	c.RemoteURL = bare
	pushed, err = c.Checkpoint(context.Background())
	require.NoError(t, err)
	assert.True(t, pushed, "unchanged tree must be re-pushed after a push outage")
	assert.Equal(t, "v2", gitOut(t, bare, "show", c.Ref+":main.go"))
}

func TestSupervisor_MaxRuntimeSelfReleaseWithFinalFlush(t *testing.T) {
	wt, bare, c := newCheckpointRepo(t)
	sup := NewSupervisor(SupervisorConfig{
		Checkpointer: c,
		Interval:     50 * time.Millisecond,
		MaxRuntime:   120 * time.Millisecond,
	})

	// Change made just before the cap fires: the final flush must capture it
	// even though no regular tick got to it.
	require.NoError(t, os.WriteFile(filepath.Join(wt, "main.go"), []byte("last-words\n"), 0644))

	done := make(chan StopReason, 1)
	go func() { done <- sup.Run(context.Background()) }()
	select {
	case reason := <-done:
		assert.Equal(t, StopMaxRuntime, reason)
	case <-time.After(10 * time.Second):
		t.Fatal("supervisor did not self-release at max_runtime")
	}

	sha := gitOut(t, bare, "rev-parse", c.Ref)
	assert.Equal(t, "last-words", gitOut(t, bare, "show", sha+":main.go"))
}

func TestSupervisor_DeadmanSelfRelease(t *testing.T) {
	_, _, c := newCheckpointRepo(t)
	// Control plane gone: every push and probe fails.
	c.RemoteURL = filepath.Join(t.TempDir(), "missing.git")

	sup := NewSupervisor(SupervisorConfig{
		Checkpointer: c,
		Interval:     50 * time.Millisecond,
		DeadmanAfter: 200 * time.Millisecond,
	})
	done := make(chan StopReason, 1)
	go func() { done <- sup.Run(context.Background()) }()
	select {
	case reason := <-done:
		assert.Equal(t, StopDeadman, reason)
	case <-time.After(10 * time.Second):
		t.Fatal("supervisor did not self-release on dead-man window")
	}
}

func TestSupervisor_InterruptRunsShutdownSequence(t *testing.T) {
	wt, bare, c := newCheckpointRepo(t)

	stopped := false
	sup := NewSupervisor(SupervisorConfig{
		Checkpointer: c,
		Interval:     time.Hour, // no regular tick will fire
		StopWork: func(context.Context) error {
			stopped = true
			return nil
		},
	})

	require.NoError(t, os.WriteFile(filepath.Join(wt, "main.go"), []byte("interrupted\n"), 0644))

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan StopReason, 1)
	go func() { done <- sup.Run(ctx) }()
	cancel() // provider interruption / operator shutdown

	select {
	case reason := <-done:
		assert.Equal(t, StopInterrupted, reason)
	case <-time.After(10 * time.Second):
		t.Fatal("supervisor did not stop on interruption")
	}

	assert.True(t, stopped, "StopWork must run before the final flush")
	sha := gitOut(t, bare, "rev-parse", c.Ref)
	assert.Equal(t, "interrupted", gitOut(t, bare, "show", sha+":main.go"))
}

func TestCheckpoint_StagedNewFileNotCaptured(t *testing.T) {
	wt, bare, c := newCheckpointRepo(t)

	// A NEW file the agent staged but has not committed: not in HEAD, so
	// tracked-only (`add -u`) staging deliberately excludes it — the design's
	// untracked-but-wanted exception (§9.2). This test locks the boundary in
	// so a change to it is a conscious decision, not an accident.
	require.NoError(t, os.WriteFile(filepath.Join(wt, "brand-new.go"), []byte("staged\n"), 0644))
	gitOut(t, wt, "add", "brand-new.go")
	// Plus a tracked change so a checkpoint actually happens.
	require.NoError(t, os.WriteFile(filepath.Join(wt, "main.go"), []byte("v2\n"), 0644))

	pushed, err := c.Checkpoint(context.Background())
	require.NoError(t, err)
	require.True(t, pushed)

	files := gitOut(t, bare, "ls-tree", "-r", "--name-only", c.Ref)
	assert.Contains(t, files, "main.go")
	assert.NotContains(t, files, "brand-new.go",
		"staged-but-uncommitted new files are excluded by design (tracked-in-HEAD only)")

	// The agent's own staging area still holds the file untouched.
	staged := gitOut(t, wt, "diff", "--cached", "--name-only")
	assert.Contains(t, staged, "brand-new.go")
}

func TestCheckpoint_RejectsNonRefsRef(t *testing.T) {
	_, _, c := newCheckpointRepo(t)
	c.Ref = "--upload-pack=evil"
	_, err := c.Checkpoint(context.Background())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "must start with refs/")
}

// TestSupervisor_HungGitCannotStarveWatchdog pins the OpTimeout guarantee: a
// checkpoint/probe that HANGS (silent partition — no RST, no fast failure)
// is killed at the per-op deadline, so the max-runtime/dead-man checks keep
// running and self-release still fires.
func TestSupervisor_HungGitCannotStarveWatchdog(t *testing.T) {
	wt, _, c := newCheckpointRepo(t)

	// A remote that accepts the request and never answers.
	release := make(chan struct{})
	hung := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		select {
		case <-release:
		case <-time.After(30 * time.Second):
		}
	}))
	t.Cleanup(hung.Close)
	answer := sync.OnceFunc(func() { close(release) })
	t.Cleanup(answer) // runs first, so Close can return
	c.RemoteURL = hung.URL
	// Ensure there is something to push so Checkpoint reaches the transport.
	require.NoError(t, os.WriteFile(filepath.Join(wt, "main.go"), []byte("v2\n"), 0644))

	sup := NewSupervisor(SupervisorConfig{
		Checkpointer: c,
		Interval:     50 * time.Millisecond,
		OpTimeout:    150 * time.Millisecond,
		DeadmanAfter: 400 * time.Millisecond,
		// Runs once the dead-man has fired: the final flush need not hang too.
		StopWork: func(context.Context) error { answer(); return nil },
	})
	done := make(chan StopReason, 1)
	go func() { done <- sup.Run(context.Background()) }()
	select {
	case reason := <-done:
		assert.Equal(t, StopDeadman, reason)
	case <-time.After(15 * time.Second):
		t.Fatal("hung git starved the watchdog — dead-man self-release never fired")
	}
}

// TestSupervisor_FailedStopWorkKeepsQuiescenceGuard pins the round-1 #164
// finding: a FAILED StopWork means the writer may still be live, so the
// final flush must keep the debounce — a churning worktree is skipped, not
// captured torn.
func TestSupervisor_FailedStopWorkKeepsQuiescenceGuard(t *testing.T) {
	wt, bare, c := newCheckpointRepo(t)
	c.Debounce = 300 * time.Millisecond

	sup := NewSupervisor(SupervisorConfig{
		Checkpointer: c,
		Interval:     time.Hour, // no periodic tick
		StopWork: func(context.Context) error {
			return assert.AnError // docker stop failed: writer NOT provably stopped
		},
	})

	// Writer still running: keep churning the worktree through shutdown.
	require.NoError(t, os.WriteFile(filepath.Join(wt, "main.go"), []byte("v2\n"), 0644))
	stop := make(chan struct{})
	churnDone := make(chan struct{})
	go func() {
		defer close(churnDone)
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			case <-time.After(50 * time.Millisecond):
				_ = os.WriteFile(filepath.Join(wt, "main.go"), []byte(strings.Repeat("y", i+1)), 0644)
			}
		}
	}()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan StopReason, 1)
	go func() { done <- sup.Run(ctx) }()
	cancel()
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("supervisor did not stop")
	}
	close(stop)
	<-churnDone

	// The debounce stayed on, the worktree never went quiescent, so no torn
	// snapshot was captured: the checkpoint ref must not exist.
	cmd := exec.Command("git", "rev-parse", "--verify", c.Ref)
	cmd.Dir = bare
	require.Error(t, cmd.Run(), "a churning worktree behind a FAILED StopWork must not be flushed")
}

// TestSupervisor_StopChannelRunsShutdownSequence: the owner can end the session
// for a reason of its own, and gets the same StopWork-then-flush as a watchdog
// stop.
func TestSupervisor_StopChannelRunsShutdownSequence(t *testing.T) {
	wt, bare, c := newCheckpointRepo(t)

	stop := make(chan StopReason, 1)
	stopped := false
	sup := NewSupervisor(SupervisorConfig{
		Checkpointer: c,
		Interval:     time.Hour, // no regular tick will fire
		StopWork: func(context.Context) error {
			stopped = true
			return nil
		},
		Stop: stop,
	})
	require.NoError(t, os.WriteFile(filepath.Join(wt, "main.go"), []byte("stopped\n"), 0644))

	done := make(chan StopReason, 1)
	go func() { done <- sup.Run(context.Background()) }()
	stop <- StopExecFailed

	select {
	case reason := <-done:
		assert.Equal(t, StopExecFailed, reason)
	case <-time.After(10 * time.Second):
		t.Fatal("supervisor did not stop when asked to")
	}
	assert.True(t, stopped, "StopWork must run before the final flush")
	sha := gitOut(t, bare, "rev-parse", c.Ref)
	assert.Equal(t, "stopped", gitOut(t, bare, "show", sha+":main.go"))
}

func TestCheckpoint_RejectsRemoteName(t *testing.T) {
	_, _, c := newCheckpointRepo(t)
	c.RemoteURL = "origin"
	_, err := c.Checkpoint(context.Background())
	require.ErrorContains(t, err, "URL or an absolute path")
}

// HEAD is read from the ref files, so packed and detached forms must resolve.
func TestCheckpoint_ReadsPackedAndDetachedHead(t *testing.T) {
	wt, bare, c := newCheckpointRepo(t)
	gitOut(t, wt, "pack-refs", "--all")
	require.NoError(t, os.WriteFile(filepath.Join(wt, "main.go"), []byte("packed\n"), 0644))
	_, err := c.Checkpoint(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "packed", gitOut(t, bare, "show", c.Ref+":main.go"))

	gitOut(t, wt, "checkout", "--detach")
	require.NoError(t, os.WriteFile(filepath.Join(wt, "main.go"), []byte("detached\n"), 0644))
	_, err = c.Checkpoint(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "detached", gitOut(t, bare, "show", c.Ref+":main.go"))
}

// A worktree that cannot be checkpointed is its own session's problem: the
// dead-man switch is about the control plane, which here still answers.
func TestSupervisor_UnreadableWorktreeDoesNotTripDeadman(t *testing.T) {
	saved := maxBorrowedBytes
	maxBorrowedBytes = 16
	t.Cleanup(func() { maxBorrowedBytes = saved })

	run := func(t *testing.T, c *Checkpointer) StopReason {
		ctx, cancel := context.WithTimeout(context.Background(), 9*time.Second)
		defer cancel()
		return NewSupervisor(SupervisorConfig{
			Checkpointer: c,
			Interval:     500 * time.Millisecond,
			OpTimeout:    3 * time.Second,
			DeadmanAfter: 6 * time.Second,
		}).Run(ctx)
	}

	t.Run("control plane up", func(t *testing.T) {
		_, _, c := newCheckpointRepo(t)
		_, err := c.Checkpoint(context.Background())
		require.ErrorIs(t, err, ErrCheckpointLocal)
		require.ErrorContains(t, err, "byte limit")

		assert.Equal(t, StopInterrupted, run(t, c))
	})
	t.Run("control plane down", func(t *testing.T) {
		_, _, c := newCheckpointRepo(t)
		c.RemoteURL = filepath.Join(t.TempDir(), "missing.git")
		assert.Equal(t, StopDeadman, run(t, c))
	})
}
