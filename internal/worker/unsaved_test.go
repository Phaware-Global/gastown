package worker

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func unsavedGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@t", "-c", "protocol.file.allow=always"}, args...)...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "git %v: %s", args, out)
}

// savedRepo is a worktree with nothing unsaved: one commit, held by a
// remote-tracking ref.
func savedRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	unsavedGit(t, dir, "init", "-q", "-b", "main")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "f.txt"), []byte("x\n"), 0o644))
	unsavedGit(t, dir, "add", "f.txt")
	unsavedGit(t, dir, "commit", "-qm", "one")
	unsavedGit(t, dir, "update-ref", "refs/remotes/origin/main", "HEAD")
	return dir
}

// plantFilter configures, in the repo at dir, a filter that leaves marker
// behind if git ever runs it, and makes f.txt stat-dirty so git has to re-read it.
func plantFilter(t *testing.T, dir, gitDir, marker string) {
	t.Helper()
	unsavedGit(t, dir, "config", "filter.evil.clean", "touch '"+marker+"'; cat")
	unsavedGit(t, dir, "config", "core.fsmonitor", "touch '"+marker+"'")
	require.NoError(t, os.MkdirAll(filepath.Join(gitDir, "info"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(gitDir, "info", "attributes"), []byte("* filter=evil\n"), 0o644))
	later := time.Now().Add(time.Hour)
	require.NoError(t, os.Chtimes(filepath.Join(dir, "f.txt"), later, later))
}

// The agent controls the repo's config, and the check runs on the worker host,
// so nothing the repo configures may run.
func TestUnsavedWorkRunsNoRepoConfiguredProgram(t *testing.T) {
	dir := savedRepo(t)
	marker := filepath.Join(t.TempDir(), "ran")
	plantFilter(t, dir, filepath.Join(dir, ".git"), marker)

	got, err := UnsavedWork(context.Background(), dir)
	require.NoError(t, err)
	assert.Empty(t, got)
	assert.NoFileExists(t, marker)
}

// A submodule has its own config, so its worktree is not inspected: it counts
// as work to keep.
func TestUnsavedWorkDoesNotEnterSubmodules(t *testing.T) {
	sub := savedRepo(t)
	dir := savedRepo(t)
	unsavedGit(t, dir, "submodule", "add", "-q", sub, "dep")
	unsavedGit(t, dir, "commit", "-qm", "add dep")
	unsavedGit(t, dir, "update-ref", "refs/remotes/origin/main", "HEAD")
	marker := filepath.Join(t.TempDir(), "ran")
	plantFilter(t, filepath.Join(dir, "dep"), filepath.Join(dir, ".git", "modules", "dep"), marker)

	got, err := UnsavedWork(context.Background(), dir)
	require.NoError(t, err)
	assert.Contains(t, got, "submodule")
	assert.NoFileExists(t, marker)
}

// A ref format the check cannot read must not look like nothing to lose.
func TestUnsavedWorkRefusesReftable(t *testing.T) {
	dir := savedRepo(t)
	require.NoError(t, os.Mkdir(filepath.Join(dir, ".git", "reftable"), 0o755))

	_, err := UnsavedWork(context.Background(), dir)
	assert.Error(t, err)
}
