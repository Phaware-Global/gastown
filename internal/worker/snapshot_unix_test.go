//go:build !windows

package worker

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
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

// swapBeforeOpen runs swap once, after name has passed its type check and
// before it is opened.
func swapBeforeOpen(t *testing.T, name string, swap func()) {
	t.Helper()
	var once sync.Once
	testBeforeOpen = func(opening string) {
		if opening == name {
			once.Do(swap)
		}
	}
	t.Cleanup(func() { testBeforeOpen = func(string) {} })
}

func TestCheckpoint_SwapBetweenCheckAndOpen(t *testing.T) {
	for kind, plant := range map[string]func(t *testing.T, path string){
		"link to a host file": func(t *testing.T, path string) {
			require.NoError(t, os.Symlink(canaryFile(t), path))
		},
		"link within the worktree": func(t *testing.T, path string) {
			require.NoError(t, os.WriteFile(path+".other", []byte("other\n"), 0644))
			require.NoError(t, os.Symlink(filepath.Base(path)+".other", path))
		},
		"pipe": func(t *testing.T, path string) {
			require.NoError(t, syscall.Mkfifo(path, 0644))
		},
	} {
		t.Run(kind, func(t *testing.T) {
			wt, bare, c := newCheckpointRepo(t)
			path := filepath.Join(wt, "main.go")
			swapBeforeOpen(t, "main.go", func() {
				require.NoError(t, os.Remove(path))
				plant(t, path)
			})

			pushed, err := c.Checkpoint(context.Background())
			require.ErrorIs(t, err, ErrCheckpointLocal)
			assert.False(t, pushed)
			assertNoCanary(t, c.GitDir)
			assertNoCanary(t, bare)
		})
	}
}

// Links already in place are recorded as links, or as the removal of what was
// tracked beneath them.
func TestCheckpoint_PlacedSymlinksAreNotFollowed(t *testing.T) {
	wt, bare, c := newCheckpointRepo(t)
	require.NoError(t, os.Mkdir(filepath.Join(wt, "dir"), 0755))
	require.NoError(t, os.WriteFile(filepath.Join(wt, "dir", "main.go"), []byte("v1\n"), 0644))
	gitOut(t, wt, "add", "dir")
	gitOut(t, wt, "commit", "-m", "dir")
	secret := canaryFile(t)
	require.NoError(t, os.Remove(filepath.Join(wt, "main.go")))
	require.NoError(t, os.Symlink(secret, filepath.Join(wt, "main.go")))
	require.NoError(t, os.RemoveAll(filepath.Join(wt, "dir")))
	require.NoError(t, os.Symlink(filepath.Dir(secret), filepath.Join(wt, "dir")))

	pushed, err := c.Checkpoint(context.Background())
	require.NoError(t, err)
	require.True(t, pushed)

	assert.Equal(t, secret, gitOut(t, bare, "show", c.Ref+":main.go"))
	assert.True(t, strings.HasPrefix(gitOut(t, bare, "ls-tree", c.Ref, "main.go"), modeSymlink))
	assert.Equal(t, "main.go", gitOut(t, bare, "ls-tree", "-r", "--name-only", c.Ref))
	assertNoCanary(t, bare)
}

// The snapshot is the tree git itself would have staged.
func TestSnapshot_MatchesGitAddUpdate(t *testing.T) {
	wt, bare, c := newCheckpointRepo(t)
	write := func(name, content string) {
		path := filepath.Join(wt, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0755))
		require.NoError(t, os.WriteFile(path, []byte(content), 0644))
	}
	for _, name := range []string{"same", "edit", "gone", "exec", "tolink", "todir", "tofile/f", "d/ space\nand é "} {
		write(name, name)
	}
	require.NoError(t, os.Symlink("same", filepath.Join(wt, "link")))
	gitOut(t, wt, "add", "-A")
	gitOut(t, wt, "commit", "-m", "files")

	write("edit", "edited\r\n")
	write("d/ space\nand é ", "edited")
	write("untracked", "u")
	require.NoError(t, os.Chmod(filepath.Join(wt, "exec"), 0755))
	for _, name := range []string{"gone", "tolink", "todir", "tofile", "link"} {
		require.NoError(t, os.RemoveAll(filepath.Join(wt, name)))
	}
	require.NoError(t, os.Symlink("edit", filepath.Join(wt, "tolink")))
	require.NoError(t, os.Symlink("edit", filepath.Join(wt, "link")))
	write("todir/new", "n")
	write("tofile", "now a file")

	pushed, err := c.Checkpoint(context.Background())
	require.NoError(t, err)
	require.True(t, pushed)

	gitOut(t, wt, "add", "-u")
	assert.Equal(t, gitOut(t, wt, "write-tree"), gitOut(t, bare, "rev-parse", c.Ref+"^{tree}"))
}

// logGitArgs puts a git on PATH that records the arguments of every call.
func logGitArgs(t *testing.T) (log string) {
	t.Helper()
	git, err := exec.LookPath("git")
	require.NoError(t, err)
	dir := t.TempDir()
	log = filepath.Join(dir, "log")
	script := fmt.Sprintf("#!/bin/sh\necho \"$*\" >>'%s'\nexec '%s' \"$@\"\n", log, git)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0700)) //nolint:gosec // G306: test script
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return log
}

// A sparse file costs the agent nothing, and git would hold all of it in memory.
func TestCheckpoint_HugeSparseFileIsSkippedUnread(t *testing.T) {
	wt, bare, c := newCheckpointRepo(t)
	path := filepath.Join(wt, "main.go")
	require.NoError(t, os.Truncate(path, 8<<30))
	log := logGitArgs(t)

	pushed, err := c.Checkpoint(context.Background())
	require.NoError(t, err)
	require.True(t, pushed)
	assert.Equal(t, "v1", gitOut(t, bare, "show", c.Ref+":main.go"))
	calls, err := os.ReadFile(log)
	require.NoError(t, err)
	assert.NotContains(t, string(calls), "hash-object", "git was handed the file")

	require.NoError(t, os.WriteFile(path, []byte("v2\n"), 0644))
	pushed, err = c.Checkpoint(context.Background())
	require.NoError(t, err)
	assert.True(t, pushed)
	assert.Equal(t, "v2", gitOut(t, bare, "show", c.Ref+":main.go"))
}

func TestCheckpoint_MaxFileBytes(t *testing.T) {
	const big = "0123456789abcdef-big\n"
	setup := func(t *testing.T) (wt, bare string, c *Checkpointer, logs *bytes.Buffer) {
		wt, bare, c = newCheckpointRepo(t)
		require.NoError(t, os.WriteFile(filepath.Join(wt, "asset"), []byte(big), 0644))
		gitOut(t, wt, "add", "asset")
		gitOut(t, wt, "commit", "-m", "asset")
		c.MaxFileBytes = 8
		logs = &bytes.Buffer{}
		c.Log = slog.New(slog.NewTextHandler(logs, nil))
		return wt, bare, c, logs
	}

	// "smudged" is what a Git LFS checkout looks like: HEAD holds a blob of
	// another size than the file.
	for name, content := range map[string]string{
		"unchanged":                big,
		"changed at the same size": strings.ToUpper(big),
		"grown or smudged":         big + "more\n",
	} {
		t.Run(name, func(t *testing.T) {
			wt, bare, c, logs := setup(t)
			require.NoError(t, os.WriteFile(filepath.Join(wt, "asset"), []byte(content), 0644))
			require.NoError(t, os.WriteFile(filepath.Join(wt, "main.go"), []byte("v2\n"), 0644))

			pushed, err := c.Checkpoint(context.Background())
			require.NoError(t, err)
			require.True(t, pushed)
			assert.Equal(t, "v2", gitOut(t, bare, "show", c.Ref+":main.go"))
			assert.Equal(t, strings.TrimSpace(big), gitOut(t, bare, "show", c.Ref+":asset"))

			require.NoError(t, os.WriteFile(filepath.Join(wt, "main.go"), []byte("v3\n"), 0644))
			pushed, err = c.Checkpoint(context.Background())
			require.NoError(t, err)
			require.True(t, pushed)
			assert.Equal(t, 1, strings.Count(logs.String(), "path=asset"), "reported once:\n%s", logs)
		})
	}

	t.Run("changed file at the limit", func(t *testing.T) {
		wt, bare, c, _ := setup(t)
		require.NoError(t, os.WriteFile(filepath.Join(wt, "main.go"), []byte("1234567\n"), 0644))

		pushed, err := c.Checkpoint(context.Background())
		require.NoError(t, err)
		assert.True(t, pushed)
		assert.Equal(t, "1234567", gitOut(t, bare, "show", c.Ref+":main.go"))
	})
}
