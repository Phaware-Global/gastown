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
	"github.com/steveyegge/gastown/internal/socket"
)

// releaseFixture provisions a session on a polecat branch and returns its
// worktree.
func releaseFixture(t *testing.T) (*Service, *socket.SocketBackend, execution.Endpoint, string) {
	t.Helper()
	proxyURL, ca, _ := startProxy(t)
	addr, svc := startService(t, proxyURL)
	b := newBackend(t, addr, ca)
	spec := polecatSpec()
	spec.Branch = "polecat/furiosa/gt-x@abc"
	ep, err := b.Provision(context.Background(), spec)
	require.NoError(t, err)
	t.Cleanup(func() { _ = b.Teardown(context.Background(), ep) })
	return svc, b, ep, filepath.Join(svc.cfg.StateDir, "worktrees", "demo", "furiosa")
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, []byte(content), 0644))
}

func TestReleaseKeepsUnsavedWork(t *testing.T) {
	cases := map[string]func(t *testing.T, wt string){
		"untracked file": func(t *testing.T, wt string) { writeFile(t, filepath.Join(wt, "new.txt"), "new\n") },
		"uncommitted change": func(t *testing.T, wt string) {
			writeFile(t, filepath.Join(wt, "main.go"), "dirty\n")
		},
		"unpushed commit": func(t *testing.T, wt string) {
			writeFile(t, filepath.Join(wt, "main.go"), "v2\n")
			git(t, wt, "commit", "-am", "work")
		},
		"unpushed commit on another branch": func(t *testing.T, wt string) {
			git(t, wt, "checkout", "-b", "side")
			git(t, wt, "commit", "--allow-empty", "-m", "side work")
			git(t, wt, "checkout", "polecat/furiosa/gt-x@abc")
		},
		"stash": func(t *testing.T, wt string) {
			writeFile(t, filepath.Join(wt, "main.go"), "stashed\n")
			git(t, wt, "stash")
		},
		"unreadable state": func(t *testing.T, wt string) {
			require.NoError(t, os.RemoveAll(filepath.Join(wt, ".git")))
		},
	}
	for name, dirty := range cases {
		t.Run(name, func(t *testing.T) {
			svc, b, ep, wt := releaseFixture(t)
			dirty(t, wt)

			err := b.Release(context.Background(), ep)
			assert.ErrorIs(t, err, execution.ErrUnsavedWork)
			assert.FileExists(t, filepath.Join(wt, "main.go"))
			assert.Len(t, svc.filtered("", ""), 1, "the session must be kept")
		})
	}
}

func TestReleaseRemovesSavedWorktree(t *testing.T) {
	svc, b, ep, wt := releaseFixture(t)
	writeFile(t, filepath.Join(wt, "main.go"), "v2\n")
	git(t, wt, "commit", "-am", "work")
	git(t, wt, "push", "origin")

	require.NoError(t, b.Release(context.Background(), ep))
	assert.NoDirExists(t, wt)
	assert.Empty(t, svc.filtered("", ""))
}

// A session that stopped itself still has its worktree, and the same rule.
func TestReleaseKeepsUnsavedWorkOfAnOrphan(t *testing.T) {
	svc, b, ep, wt := releaseFixture(t)
	writeFile(t, filepath.Join(wt, "new.txt"), "new\n")
	svc.mu.Lock()
	sess := svc.sessions[ep.ID]
	svc.mu.Unlock()
	svc.stopSession(sess, "max-runtime")
	require.Eventually(t, func() bool {
		svc.mu.Lock()
		defer svc.mu.Unlock()
		_, orphaned := svc.orphans[ep.ID]
		return orphaned
	}, 15*time.Second, 50*time.Millisecond)

	err := b.Release(context.Background(), ep)
	assert.ErrorIs(t, err, execution.ErrUnsavedWork)
	assert.ErrorIs(t, err, execution.ErrOrphanedUnsavedWork)
	assert.FileExists(t, filepath.Join(wt, "new.txt"))
	assert.Len(t, svc.filtered("", ""), 1)

	require.NoError(t, os.Remove(filepath.Join(wt, "new.txt")))
	require.NoError(t, b.Release(context.Background(), ep))
	assert.NoDirExists(t, wt)
}

// A running agent (detached from its pane) can still write, so its worktree is
// not judged, let alone removed.
func TestReleaseRefusesWhileTheAgentRuns(t *testing.T) {
	svc, b, ep, wt := releaseFixture(t)
	svc.mu.Lock()
	sess := svc.sessions[ep.ID]
	sess.exec = &agentExec{sess: sess, state: execDetached}
	svc.mu.Unlock()
	t.Cleanup(func() {
		svc.mu.Lock()
		sess.exec = nil
		svc.mu.Unlock()
	})

	assert.Error(t, b.Release(context.Background(), ep))
	assert.DirExists(t, wt)
}

// A session another connection is tearing down loses its worktree while it is
// checked: that answers busy, not that work is being kept.
func TestReleaseOfASessionBeingTornDownIsNotUnsavedWork(t *testing.T) {
	svc, b, ep, wt := releaseFixture(t)
	svc.mu.Lock()
	sess := svc.sessions[ep.ID]
	sess.tearingDown = true
	svc.mu.Unlock()
	t.Cleanup(func() {
		svc.mu.Lock()
		sess.tearingDown = false
		svc.mu.Unlock()
	})
	require.NoError(t, os.RemoveAll(filepath.Join(wt, ".git")))

	err := b.Release(context.Background(), ep)
	assert.ErrorContains(t, err, "busy")
	assert.NotErrorIs(t, err, execution.ErrUnsavedWork)
}
