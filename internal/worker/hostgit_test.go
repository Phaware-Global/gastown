package worker

import (
	"context"
	"crypto/rand"
	"io/fs"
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

// foreignRepo is another repository on the host, holding one packed commit.
func foreignRepo(t *testing.T) (objects, commit string) {
	t.Helper()
	other, _, _ := newCheckpointRepo(t)
	require.NoError(t, os.WriteFile(filepath.Join(other, "main.go"), []byte("theirs\n"), 0644))
	gitOut(t, other, "commit", "-am", "theirs")
	commit = gitOut(t, other, "rev-parse", "HEAD")
	gitOut(t, other, "repack", "-a", "-d")
	return filepath.Join(other, ".git", "objects"), commit
}

// A link in the object store must not lend the host another repository's
// objects.
func TestCheckpoint_RefusesLinkedObjects(t *testing.T) {
	for _, linked := range []string{"objects/pack", "objects/ab", "objects", "refs"} {
		t.Run(linked, func(t *testing.T) {
			foreign, _ := foreignRepo(t)
			wt, _, c := newCheckpointRepo(t)
			path := filepath.Join(wt, ".git", linked)
			require.NoError(t, os.RemoveAll(path))
			require.NoError(t, os.Symlink(filepath.Join(foreign, "pack"), path))
			_, err := c.Checkpoint(context.Background())
			require.ErrorContains(t, err, "symlink")
		})
	}
}

// An alternates file, however late it appears, is never read.
func TestCheckpoint_IgnoresAlternates(t *testing.T) {
	foreign, theirs := foreignRepo(t)
	wt, _, c := newCheckpointRepo(t)
	alternates := filepath.Join(wt, ".git", "objects", "info", "alternates")
	require.NoError(t, os.WriteFile(alternates, []byte(foreign+"\n"), 0644))

	require.NoError(t, os.WriteFile(filepath.Join(wt, "main.go"), []byte("v2\n"), 0644))
	_, err := c.Checkpoint(context.Background())
	require.NoError(t, err)

	require.NoError(t, os.WriteFile(filepath.Join(wt, ".git", "HEAD"), []byte(theirs+"\n"), 0644))
	_, err = c.Checkpoint(context.Background())
	require.Error(t, err, "a commit held only by the other repository must not resolve")
}

func dirSize(t *testing.T, dir string) (size int64) {
	t.Helper()
	require.NoError(t, filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		fi, err := d.Info()
		if err == nil {
			size += fi.Size()
		}
		return err
	}))
	return size
}

// Rewriting a large tracked file must not grow the host repository by that
// much every time, whether git stored it loose or as a pack.
func TestCheckpoint_HostRepoStaysBounded(t *testing.T) {
	for name, threshold := range map[string]string{"loose": "", "packed": "1k"} {
		t.Run(name, func(t *testing.T) {
			wt, bare, c := newCheckpointRepo(t)
			const size = 1 << 20
			data := make([]byte, size)
			for i := range 5 {
				_, err := rand.Read(data)
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(filepath.Join(wt, "main.go"), data, 0644))
				if i == 1 && threshold != "" {
					gitOut(t, c.GitDir, "config", "core.bigFileThreshold", threshold)
				}
				pushed, err := c.Checkpoint(context.Background())
				require.NoError(t, err)
				require.True(t, pushed)
			}
			assert.Less(t, dirSize(t, c.GitDir), int64(2*size))
			assert.Equal(t, gitOut(t, wt, "hash-object", "main.go"), gitOut(t, bare, "rev-parse", c.Ref+":main.go"))
		})
	}
}

func TestValidateRemoteURL(t *testing.T) {
	for _, ok := range []string{"http://127.0.0.1:1/v1/git/r", "https://h/r", "file:///r", "/r"} {
		assert.NoError(t, ValidateRemoteURL(ok), ok)
	}
	for _, bad := range []string{"", "origin", "git@host:repo", "ssh://host/repo", "ext::sh", "../r"} {
		assert.Error(t, ValidateRemoteURL(bad), bad)
	}
}
