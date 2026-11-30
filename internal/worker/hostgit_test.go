package worker

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// markerScript writes an executable that records that it ran. The clean
// filter passes stdin through; the others fail, so git never waits on them.
func markerScript(t *testing.T, markers, name string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name+".sh")
	then := "exit 1"
	if name == "clean-filter" {
		then = "cat"
	}
	script := "#!/bin/sh\ntouch '" + filepath.Join(markers, name) + "'\n" + then + "\n"
	require.NoError(t, os.WriteFile(path, []byte(script), 0755))
	return path
}

// assertNoMarkers fails if any program named by the worktree's config ran.
func assertNoMarkers(t *testing.T, markers string) {
	t.Helper()
	ran, err := os.ReadDir(markers)
	require.NoError(t, err)
	for _, m := range ran {
		assert.Fail(t, "a program named by the worktree ran on the host", m.Name())
	}
}

// plantPrograms makes every program-naming setting of repo's config, hooks and
// attributes write a marker.
func plantPrograms(t *testing.T, repo, markers string) {
	t.Helper()
	hook := markerScript(t, markers, "hook")
	script, err := os.ReadFile(hook)
	require.NoError(t, err)
	hooks := filepath.Join(gitOut(t, repo, "rev-parse", "--absolute-git-dir"), "hooks")
	require.NoError(t, os.MkdirAll(hooks, 0755))
	for _, name := range []string{"pre-push", "reference-transaction", "post-index-change"} {
		require.NoError(t, os.WriteFile(filepath.Join(hooks, name), script, 0755))
	}
	require.NoError(t, os.WriteFile(filepath.Join(repo, ".gitattributes"), []byte("* filter=planted\n"), 0644))
	gitOut(t, repo, "config", "filter.planted.clean", markerScript(t, markers, "clean-filter"))
	gitOut(t, repo, "config", "core.fsmonitor", markerScript(t, markers, "fsmonitor"))
	gitOut(t, repo, "config", "core.sshCommand", markerScript(t, markers, "ssh-command"))
	gitOut(t, repo, "config", "credential.helper", "!"+markerScript(t, markers, "credential-helper"))
}

func TestCheckpoint_RunsNoProgramFromWorktreeConfig(t *testing.T) {
	wt, bare, c := newCheckpointRepo(t)
	markers := t.TempDir()
	plantPrograms(t, wt, markers)
	require.NoError(t, os.WriteFile(filepath.Join(wt, "main.go"), []byte("v2\n"), 0644))

	pushed, err := c.Checkpoint(context.Background())
	assert.NoError(t, err)
	assert.True(t, pushed)
	assert.NoError(t, c.Probe(context.Background()))

	assertNoMarkers(t, markers)
	assert.Equal(t, "v2", gitOut(t, bare, "show", c.Ref+":main.go"))
}

// The worktree's remotes and URL rewrites do not choose where a checkpoint
// goes, nor what carries it there.
func TestCheckpoint_IgnoresWorktreeRemotes(t *testing.T) {
	wt, bare, c := newCheckpointRepo(t)
	markers := t.TempDir()
	plantPrograms(t, wt, markers)
	gitOut(t, wt, "remote", "set-url", "origin", "ssh://planted.invalid/repo")
	gitOut(t, wt, "config", "url.ssh://planted.invalid/.insteadOf", filepath.Dir(bare)+"/")
	require.NoError(t, os.WriteFile(filepath.Join(wt, "main.go"), []byte("v2\n"), 0644))

	_, err := c.Checkpoint(context.Background())
	assert.NoError(t, err)

	assertNoMarkers(t, markers)
}

// A submodule has its own agent-writable config, which must not be read
// either.
func TestCheckpoint_RunsNoProgramFromSubmodule(t *testing.T) {
	wt, bare, c := newCheckpointRepo(t)
	sub := filepath.Join(wt, "sub")
	gitOut(t, wt, "init", sub)
	require.NoError(t, os.WriteFile(filepath.Join(sub, "f"), []byte("v1\n"), 0644))
	gitOut(t, sub, "add", "f")
	gitOut(t, sub, "commit", "-m", "sub")
	gitOut(t, wt, "add", "sub")
	gitOut(t, wt, "commit", "-m", "add sub")
	pinned := gitOut(t, sub, "rev-parse", "HEAD")

	markers := t.TempDir()
	plantPrograms(t, sub, markers)
	require.NoError(t, os.WriteFile(filepath.Join(sub, "f"), []byte("v2\n"), 0644))
	require.NoError(t, os.WriteFile(filepath.Join(wt, "main.go"), []byte("v2\n"), 0644))

	_, err := c.Checkpoint(context.Background())
	assert.NoError(t, err)

	assertNoMarkers(t, markers)
	// The submodule stays at the commit HEAD records.
	assert.Contains(t, gitOut(t, bare, "ls-tree", c.Ref, "sub"), pinned)
}
