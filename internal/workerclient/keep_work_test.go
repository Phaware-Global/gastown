package workerclient

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/steveyegge/gastown/internal/execution"
	"github.com/steveyegge/gastown/internal/worker"
)

// A polecat started on its next bead must not discard what the live session of
// its previous one never saved.
func TestProvision_NewBranchKeepsUnsavedWork(t *testing.T) {
	_, b, ep, wt := releaseFixture(t)
	writeFile(t, filepath.Join(wt, "new.txt"), "new\n")

	spec := polecatSpec()
	spec.Branch = "polecat/furiosa/gt-y@def"
	_, err := b.Provision(context.Background(), spec)
	assert.ErrorIs(t, err, execution.ErrUnsavedWork)
	assert.FileExists(t, filepath.Join(wt, "new.txt"))
	eps, err := b.Discover(context.Background(), execution.IdentityTags{})
	require.NoError(t, err)
	assert.Equal(t, []execution.Endpoint{ep}, eps, "the session must be kept")
}

func orphanIt(t *testing.T, svc *Service, id string) {
	t.Helper()
	svc.mu.Lock()
	sess := svc.sessions[id]
	svc.mu.Unlock()
	svc.stopSession(sess, worker.StopMaxRuntime)
	require.Eventually(t, func() bool {
		svc.mu.Lock()
		defer svc.mu.Unlock()
		_, orphaned := svc.orphans[id]
		return orphaned
	}, 15*time.Second, 50*time.Millisecond)
}

// Opening a session re-clones the polecat's worktree. One left by a session the
// watchdog orphaned must survive that while it holds work.
func TestSessionOpen_KeepsAnOrphansUnsavedWork(t *testing.T) {
	svc, b, ep, wt := releaseFixture(t)
	writeFile(t, filepath.Join(wt, "new.txt"), "new\n")
	orphanIt(t, svc, ep.ID)
	spec := polecatSpec()
	spec.Branch = "polecat/furiosa/gt-x@abc"

	_, err := b.Provision(context.Background(), spec)
	assert.ErrorIs(t, err, execution.ErrUnsavedWork)
	assert.FileExists(t, filepath.Join(wt, "new.txt"))
	// Still known as an orphan, so it can still be released once saved.
	assert.ErrorIs(t, b.Release(context.Background(), ep), execution.ErrOrphanedUnsavedWork)

	require.NoError(t, os.Remove(filepath.Join(wt, "new.txt")))
	_, err = b.Provision(context.Background(), spec)
	require.NoError(t, err)
}

// A worktree with no session record (a lost sessions.json) is judged the same.
func TestSessionOpen_KeepsAnUnrecordedWorktreesUnsavedWork(t *testing.T) {
	svc, b, ep, wt := releaseFixture(t)
	writeFile(t, filepath.Join(wt, "new.txt"), "new\n")
	orphanIt(t, svc, ep.ID)
	svc.mu.Lock()
	delete(svc.orphans, ep.ID)
	svc.mu.Unlock()
	spec := polecatSpec()
	spec.Branch = "polecat/furiosa/gt-x@abc"

	_, err := b.Provision(context.Background(), spec)
	assert.ErrorIs(t, err, execution.ErrUnsavedWork)
	assert.FileExists(t, filepath.Join(wt, "new.txt"))
}

type emptyCertSigner struct{}

func (emptyCertSigner) SignSessionCSR(context.Context, []byte, string, string) ([]byte, []byte, time.Time, error) {
	return nil, nil, time.Time{}, nil
}

// A bringup that fails once the cert has arrived must answer the cert request:
// the orchestrator drops a reply to any other and waits out its deadline.
func TestSessionOpen_AnswersAnIdentityFailureAfterTheCert(t *testing.T) {
	proxyURL, ca, _ := startProxy(t)
	addr, _ := startService(t, proxyURL)
	b := newBackend(t, addr, ca)
	b.Signer = emptyCertSigner{}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, err := b.Provision(ctx, polecatSpec())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cert message missing cert or ca")
}

// An orphaned session can be re-opened at once, so its identity must be gone by
// then: removing it later would take the new session's with it.
func TestOrphan_ShredsIdentityBeforeTheSessionCanBeReopened(t *testing.T) {
	svc, _, ep, _ := releaseFixture(t)
	idDir := filepath.Join(svc.cfg.StateDir, "identity", ep.ID)
	require.DirExists(t, idDir)
	statErr := make(chan error, 1)
	svc.orphanedHook = func() {
		_, err := os.Stat(idDir)
		statErr <- err
	}
	svc.mu.Lock()
	sess := svc.sessions[ep.ID]
	svc.mu.Unlock()
	svc.stopSession(sess, worker.StopMaxRuntime)

	select {
	case err := <-statErr:
		assert.ErrorIs(t, err, os.ErrNotExist)
	case <-time.After(15 * time.Second):
		t.Fatal("session was never orphaned")
	}
}
