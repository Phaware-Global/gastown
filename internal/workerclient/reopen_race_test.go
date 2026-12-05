//go:build !windows

package workerclient

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/steveyegge/gastown/internal/proxy"
)

// A session's worktree path is fixed by its rig and polecat, so a session_open
// accepted while the previous holder of the id is still being cleaned up can
// have its new clone removed by that cleanup. These tests park the cleanup in
// the docker stand-in's `rm` and open the session again meanwhile.

// holdDocker makes the next matching docker call after a `run` block, and
// returns a func that waits for it to block and one that lets it continue.
func holdDocker(t *testing.T, dockerDir, pattern string) (waitHeld, release func()) {
	t.Helper()
	writeFile(t, filepath.Join(dockerDir, "hold"), pattern)
	release = func() { writeFile(t, filepath.Join(dockerDir, "release"), "") }
	t.Cleanup(release)
	waitHeld = func() {
		require.Eventually(t, func() bool {
			_, err := os.Stat(filepath.Join(dockerDir, "held"))
			return err == nil
		}, 30*time.Second, 20*time.Millisecond, "cleanup never reached docker %q", pattern)
	}
	return waitHeld, release
}

// reopenDuringCleanup opens the session again while its cleanup is parked,
// then releases the cleanup and requires that whatever the open was answered,
// a session it was given keeps its worktree. A refused open must succeed once
// the cleanup is over.
func reopenDuringCleanup(t *testing.T, svc *Service, addr string, ca *proxy.CA, release func(), cleanupDone <-chan error) {
	t.Helper()
	wt := filepath.Join(svc.cfg.StateDir, "worktrees", "demo", "furiosa")
	idDir := filepath.Join(svc.cfg.StateDir, "identity", reattachSession)
	b := newBackend(t, addr, ca)

	_, openErr := b.Provision(context.Background(), polecatSpec())
	release()
	select {
	case <-cleanupDone:
	case <-time.After(30 * time.Second):
		t.Fatal("cleanup did not finish")
	}
	if openErr != nil {
		_, err := b.Provision(context.Background(), polecatSpec())
		require.NoError(t, err, "open after cleanup (refused during it with: %v)", openErr)
	}
	assert.DirExists(t, wt, "the new session's worktree was removed by the old session's cleanup")
	assert.DirExists(t, idDir, "the new session's identity was removed by the old session's cleanup")
}

func TestReopenDuringFailedBringupCleanupKeepsTheNewWorktree(t *testing.T) {
	dockerDir := fakeDockerOnPath(t)
	proxyURL, ca, _ := startProxy(t)
	addr, svc := startService(t, proxyURL, containerMode)
	writeFile(t, filepath.Join(dockerDir, "fail"), "run -d\n")
	waitHeld, release := holdDocker(t, dockerDir, "rm -f")

	done := make(chan error, 1)
	b := newContainerBackend(t, addr, ca)
	go func() {
		_, err := b.Provision(context.Background(), polecatSpec())
		done <- err
	}()
	waitHeld()

	reopenDuringCleanup(t, svc, addr, ca, release, done)
}

func TestReopenDuringOrphanTeardownKeepsTheNewWorktree(t *testing.T) {
	dockerDir := fakeDockerOnPath(t)
	proxyURL, ca, _ := startProxy(t)
	addr, svc := startService(t, proxyURL, containerMode)
	b := newContainerBackend(t, addr, ca)
	ep, err := b.Provision(context.Background(), polecatSpec())
	require.NoError(t, err)
	orphanIt(t, svc, ep.ID)
	waitHeld, release := holdDocker(t, dockerDir, "rm -f cid1")

	done := make(chan error, 1)
	go func() { done <- b.Teardown(context.Background(), ep) }()
	waitHeld()

	reopenDuringCleanup(t, svc, addr, ca, release, done)
}

// The watchdog can orphan a session between a teardown finding it live and
// teardownSession reading it.
func TestReopenDuringTeardownOfAJustOrphanedSessionKeepsTheNewWorktree(t *testing.T) {
	dockerDir := fakeDockerOnPath(t)
	proxyURL, ca, _ := startProxy(t)
	addr, svc := startService(t, proxyURL, containerMode)
	ep, err := newContainerBackend(t, addr, ca).Provision(context.Background(), polecatSpec())
	require.NoError(t, err)
	svc.mu.Lock()
	sess := svc.sessions[ep.ID]
	svc.mu.Unlock()
	orphanIt(t, svc, ep.ID)
	waitHeld, release := holdDocker(t, dockerDir, "rm -f cid1")

	done := make(chan error, 1)
	go func() {
		svc.teardownSession(sess, true)
		done <- nil
	}()
	waitHeld()

	reopenDuringCleanup(t, svc, addr, ca, release, done)
}

// A bringup refused before it took the worktree hands the orphan record back.
// A teardown arriving during its cleanup must find that record, and the id must
// stay refused until the bringup's cleanup has finished as well.
func TestTeardownDuringFailedReopenCleanupRemovesTheOrphan(t *testing.T) {
	dockerDir := fakeDockerOnPath(t)
	proxyURL, ca, _ := startProxy(t)
	addr, svc := startService(t, proxyURL, containerMode)
	b := newContainerBackend(t, addr, ca)
	ep, err := b.Provision(context.Background(), polecatSpec())
	require.NoError(t, err)
	orphanIt(t, svc, ep.ID)
	wt := filepath.Join(svc.cfg.StateDir, "worktrees", "demo", "furiosa")
	writeFile(t, filepath.Join(wt, "new.txt"), "new\n") // refuses the re-open

	held, release := make(chan struct{}), make(chan struct{})
	releaseOnce := sync.OnceFunc(func() { close(release) })
	t.Cleanup(releaseOnce)
	var first atomic.Bool
	svc.removeIdentity = func(dir string) error {
		if first.CompareAndSwap(false, true) {
			close(held)
			<-release
		}
		return os.RemoveAll(dir)
	}

	done := make(chan error, 1)
	go func() {
		_, err := newContainerBackend(t, addr, ca).Provision(context.Background(), polecatSpec())
		done <- err
	}()
	select {
	case <-held:
	case <-time.After(30 * time.Second):
		t.Fatal("the refused bringup never reached its cleanup")
	}

	require.NoError(t, newContainerBackend(t, addr, ca).Teardown(context.Background(), ep))
	assert.GreaterOrEqual(t, indexOf(fakeDockerLog(t, dockerDir), "rm -f cid1"), 0, "the orphan's container was left behind")
	assert.NoDirExists(t, wt, "the orphan's worktree was left behind")

	_, err = newContainerBackend(t, addr, ca).Provision(context.Background(), polecatSpec())
	assert.ErrorContains(t, err, "still being torn down")

	releaseOnce()
	select {
	case err := <-done:
		require.Error(t, err)
	case <-time.After(30 * time.Second):
		t.Fatal("cleanup did not finish")
	}
	svc.mu.Lock()
	_, orphaned := svc.orphans[ep.ID]
	svc.mu.Unlock()
	assert.False(t, orphaned, "the torn-down orphan was recorded again")
	_, err = newContainerBackend(t, addr, ca).Provision(context.Background(), polecatSpec())
	require.NoError(t, err, "open after cleanup")
}
