package worker

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// UnsavedWork describes what removing a polecat worktree would destroy:
// untracked files, uncommitted changes, stashes, commits on HEAD or a local
// branch that no remote-tracking ref holds, and populated submodules.
// Checkpoints do not count, since they carry neither untracked files nor
// history. "" means nothing would be lost. An error means the state is unknown,
// which a caller must not read as nothing.
//
// The agent controls the repo's config and attributes and this runs on the
// worker host, so git never reads that config: see isolatedGitDir. Submodules
// carry their own, so they are not entered.
func UnsavedWork(ctx context.Context, worktree string) (string, error) {
	if worktree == "" {
		return "", nil
	}
	if _, err := os.Stat(worktree); errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	gitDir, err := isolatedGitDir(worktree)
	if err != nil {
		return "", fmt.Errorf("reading the git directory of %s: %w", worktree, err)
	}
	defer func() { _ = os.RemoveAll(gitDir) }()

	git := func(args ...string) (string, error) {
		cmd := exec.CommandContext(ctx, "git", append([]string{
			"--git-dir=" + gitDir, "--work-tree=" + worktree,
			// The index is the agent's too: do not trust its caches.
			"-c", "core.fsmonitor=false", "-c", "core.untrackedCache=false",
		}, args...)...)
		cmd.Dir = worktree
		cmd.Env = isolatedGitEnv(gitDir)
		cmd.WaitDelay = time.Second
		out, err := cmd.Output()
		if err != nil {
			return "", fmt.Errorf("git %s in %s: %w", args[0], worktree, err)
		}
		return strings.TrimSpace(string(out)), nil
	}

	var found []string
	for _, check := range []struct {
		what string
		args []string
	}{
		// "dirty" keeps status from running a second git inside a submodule,
		// which would read the submodule's config.
		{"uncommitted or untracked path(s)", []string{"status", "--porcelain", "--untracked-files=all", "--ignore-submodules=dirty"}},
		{"stash(es)", []string{"stash", "list"}},
		{"unpushed commit(s)", []string{"log", "--format=%h", "HEAD", "--branches", "--not", "--remotes", "--"}},
	} {
		out, err := git(check.args...)
		if err != nil {
			return "", err
		}
		if out != "" {
			found = append(found, fmt.Sprintf("%d %s", strings.Count(out, "\n")+1, check.what))
		}
	}

	index, err := git("ls-files", "--stage", "-z")
	if err != nil {
		return "", err
	}
	submodules := 0
	for _, entry := range strings.Split(index, "\x00") {
		meta, path, ok := strings.Cut(entry, "\t")
		if !ok || !strings.HasPrefix(meta, "160000 ") {
			continue
		}
		files, err := os.ReadDir(filepath.Join(worktree, path))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return "", fmt.Errorf("reading submodule %s in %s: %w", path, worktree, err)
		}
		if len(files) > 0 {
			submodules++
		}
	}
	if submodules > 0 {
		found = append(found, fmt.Sprintf("%d submodule checkout(s), which are not inspected", submodules))
	}
	return strings.Join(found, ", "), nil
}

// isolatedGitDir makes a scratch git directory holding the worktree repo's
// data (HEAD, objects, refs, index, excludes) but none of its config or hooks,
// so nothing the repo names as a program can be run. The caller removes it.
func isolatedGitDir(worktree string) (_ string, err error) {
	repo := filepath.Join(worktree, ".git")
	head := filepath.Join(repo, "HEAD")
	info, err := os.Lstat(head)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || info.Size() > 4096 {
		return "", fmt.Errorf("%s is not a HEAD file", head)
	}
	// Refs in a reftable would read here as no refs at all.
	if _, err := os.Lstat(filepath.Join(repo, "reftable")); !errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("%s uses a ref format this check cannot read", repo)
	}
	content, err := os.ReadFile(head)
	if err != nil {
		return "", err
	}

	dir, err := os.MkdirTemp("", "gt-unsaved-")
	if err != nil {
		return "", err
	}
	defer func() {
		if err != nil {
			_ = os.RemoveAll(dir)
		}
	}()
	if err := os.WriteFile(filepath.Join(dir, "HEAD"), content, 0o600); err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(dir, "config"), []byte("[core]\n\trepositoryformatversion = 0\n\tbare = false\n"), 0o600); err != nil {
		return "", err
	}
	if err := os.Mkdir(filepath.Join(dir, "info"), 0o700); err != nil {
		return "", err
	}
	// A link to something the repo does not have dangles, which git reads as
	// absent.
	for _, name := range []string{"objects", "refs", "packed-refs", "logs", "index", "shallow", filepath.Join("info", "exclude")} {
		target, err := filepath.Abs(filepath.Join(repo, name))
		if err != nil {
			return "", err
		}
		if err := os.Symlink(target, filepath.Join(dir, name)); err != nil {
			return "", err
		}
	}
	return dir, nil
}

// isolatedGitEnv drops the host's system and user config, which could define a
// program for an attribute the repo sets, and any inherited GIT_ variable.
func isolatedGitEnv(home string) []string {
	var env []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "GIT_") {
			env = append(env, kv)
		}
	}
	return append(env,
		"HOME="+home, "XDG_CONFIG_HOME="+home,
		"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull,
		// The check writes nothing to the repo and fetches nothing.
		"GIT_OPTIONAL_LOCKS=0", "GIT_NO_LAZY_FETCH=1", "GIT_NO_REPLACE_OBJECTS=1",
	)
}
