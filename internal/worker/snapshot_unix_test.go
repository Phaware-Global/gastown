//go:build !windows

package worker

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const canary = "canary-host-secret-7f3a9c"

// canaryFile is a file on the host that no checkpoint may contain.
func canaryFile(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "main.go")
	require.NoError(t, os.WriteFile(path, []byte(canary+"\n"), 0600))
	return path
}

// assertNoCanary reads every object of repo, reachable or not.
func assertNoCanary(t *testing.T, repo string) {
	t.Helper()
	all := gitOut(t, repo, "cat-file", "--batch-all-objects", "--batch")
	assert.NotContains(t, all, canary, "host file content reached %s", repo)
}

// git opens .gitattributes in whatever work tree it is given, so an unopened
// one shows git was given none.
func TestCheckpoint_GitNeverReadsWorktree(t *testing.T) {
	wt, _, c := newCheckpointRepo(t)
	require.NoError(t, os.WriteFile(filepath.Join(wt, "main.go"), []byte("v2\n"), 0644))
	neverOpened := plantPipe(t, filepath.Join(wt, ".gitattributes"))

	pushed, err := c.Checkpoint(context.Background())
	assert.NoError(t, err)
	assert.True(t, pushed)
	neverOpened()
}

// A tracked file flipping between itself and a link to a host file, while
// checkpoints are taken.
func TestCheckpoint_SymlinkSwapRaceNeverLeaksCanary(t *testing.T) {
	wt, bare, c := newCheckpointRepo(t)
	secret := canaryFile(t)
	target := filepath.Join(wt, "main.go")
	scratch := t.TempDir()

	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		file, link := filepath.Join(scratch, "file"), filepath.Join(scratch, "link")
		for {
			select {
			case <-stop:
				return
			default:
			}
			_ = os.WriteFile(file, []byte("v2\n"), 0644)
			_ = os.Rename(file, target)
			_ = os.Symlink(secret, link)
			_ = os.Rename(link, target)
		}
	}()
	for range 40 {
		// A checkpoint that sees the swap may fail; it must not leak.
		_, _ = c.Checkpoint(context.Background())
	}
	close(stop)
	<-done

	assertNoCanary(t, c.GitDir)
	assertNoCanary(t, bare)
}
