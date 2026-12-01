//go:build !windows

package worker

import (
	"context"
	"os"
	"os/exec"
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

// A slow link is not a hung worktree: push and ls-remote answer to the
// caller's deadline, however long past GitTimeout they run.
func TestCheckpoint_NetworkGitOutlivesGitTimeout(t *testing.T) {
	wt, bare, c := newCheckpointRepo(t)
	c.GitTimeout = 3 * time.Second
	require.NoError(t, os.WriteFile(filepath.Join(wt, "main.go"), []byte("v2\n"), 0644))

	// Host git reads no repository config that could slow the transport, so
	// the delay comes from a git wrapper on PATH.
	realGit, err := exec.LookPath("git")
	require.NoError(t, err)
	bin := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(bin, "git"), []byte(`#!/bin/sh
for a in "$@"; do case "$a" in push|ls-remote) sleep 4 ;; esac; done
exec "`+realGit+`" "$@"
`), 0755))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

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
