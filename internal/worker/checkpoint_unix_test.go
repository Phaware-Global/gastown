//go:build !windows

package worker

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// slowGit puts a git on PATH that stalls before running the named commands.
func slowGit(t *testing.T, seconds int, commands string) {
	t.Helper()
	realGit, err := exec.LookPath("git")
	require.NoError(t, err)
	bin := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(bin, "git"), fmt.Appendf(nil, `#!/bin/sh
for a in "$@"; do case "$a" in %s) sleep %d ;; esac; done
exec "%s" "$@"
`, commands, seconds, realGit), 0755))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestCheckpoint_HungLocalGitFailsWithinGitTimeout(t *testing.T) {
	wt, _, c := newCheckpointRepo(t)
	require.NoError(t, os.WriteFile(filepath.Join(wt, "main.go"), []byte("v2\n"), 0644))
	c.GitTimeout = 3 * time.Second
	slowGit(t, 30, "hash-object")

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	pushed, err := c.Checkpoint(ctx)

	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.False(t, pushed)
	assert.NoError(t, ctx.Err(), "the per-command timeout must fire, not the caller's deadline")
}

// A slow link is not a hung worktree: push and ls-remote answer to the
// caller's deadline, however long past GitTimeout they run.
func TestCheckpoint_NetworkGitOutlivesGitTimeout(t *testing.T) {
	wt, bare, c := newCheckpointRepo(t)
	c.GitTimeout = 3 * time.Second
	require.NoError(t, os.WriteFile(filepath.Join(wt, "main.go"), []byte("v2\n"), 0644))

	// Host git reads no repository config that could slow the transport.
	slowGit(t, 4, "push|ls-remote")

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	start := time.Now()
	pushed, err := c.Checkpoint(ctx)

	require.NoError(t, err)
	assert.True(t, pushed)
	assert.NotEmpty(t, gitOut(t, bare, "rev-parse", c.Ref))
	assert.NoError(t, c.Probe(ctx))
	assert.GreaterOrEqual(t, time.Since(start), 8*time.Second, "both network commands must have been delayed")
}
