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

// git blocks forever opening a FIFO, and the agent needs no privilege to
// leave one where `add -u` looks for attributes.
func TestCheckpoint_FIFOAttributesFailsWithinGitTimeout(t *testing.T) {
	wt, _, c := newCheckpointRepo(t)
	c.GitTimeout = time.Second
	require.NoError(t, os.WriteFile(filepath.Join(wt, "main.go"), []byte("v2\n"), 0644))
	require.NoError(t, syscall.Mkfifo(filepath.Join(wt, ".gitattributes"), 0644))

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	pushed, err := c.Checkpoint(ctx)

	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.False(t, pushed)
	assert.NoError(t, ctx.Err(), "the per-command timeout must fire, not the caller's deadline")
}
