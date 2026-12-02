//go:build !windows

package worker

import (
	"context"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// plantPipe puts a FIFO at path and returns a check that nothing opened it for
// reading: a writer's open stays blocked until a reader opens the other end.
func plantPipe(t *testing.T, path string) (assertNeverOpened func()) {
	t.Helper()
	require.NoError(t, os.RemoveAll(path))
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0755))
	require.NoError(t, syscall.Mkfifo(path, 0644))
	opened := make(chan struct{})
	go func() {
		defer close(opened)
		if w, err := os.OpenFile(path, os.O_WRONLY, 0); err == nil {
			_ = w.Close()
		}
	}()
	return func() {
		t.Helper()
		select {
		case <-opened:
			assert.Fail(t, "the pipe was opened", path)
		case <-time.After(200 * time.Millisecond):
		}
		// Release the writer.
		r, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
		require.NoError(t, err)
		<-opened
		_ = r.Close()
	}
}

func TestCheckpoint_NeverOpensSpecialFiles(t *testing.T) {
	for _, planted := range []string{
		"HEAD",
		"objects/pack",
		"objects/ab/0123456789012345678901234567890123456a",
	} {
		t.Run(planted, func(t *testing.T) {
			wt, _, c := newCheckpointRepo(t)
			neverOpened := plantPipe(t, filepath.Join(wt, ".git", planted))
			_, err := c.Checkpoint(context.Background())
			require.ErrorContains(t, err, "is not a")
			neverOpened()
		})
	}
}
