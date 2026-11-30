package worker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// UnsavedWork describes what removing a polecat worktree would destroy:
// untracked files, uncommitted changes, stashes, and commits on HEAD or a
// local branch that no remote-tracking ref holds. Checkpoints do not count,
// since they carry neither untracked files nor history. "" means nothing
// would be lost. An error means the state is unknown, which a caller must not
// read as nothing.
func UnsavedWork(ctx context.Context, worktree string) (string, error) {
	if worktree == "" {
		return "", nil
	}
	if _, err := os.Stat(worktree); errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	// --git-dir so a worktree that lost its .git is an error rather than a
	// search of its parents. The agent could write this repo's config, so the
	// settings that run a program are turned off.
	git := func(args ...string) (string, error) {
		cmd := exec.CommandContext(ctx, "git", append([]string{
			"--git-dir=" + filepath.Join(worktree, ".git"), "--work-tree=" + worktree,
			"-c", "core.fsmonitor=false", "-c", "core.hooksPath=" + os.DevNull,
		}, args...)...)
		cmd.Dir = worktree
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
		{"uncommitted or untracked path(s)", []string{"status", "--porcelain", "--untracked-files=all", "--ignore-submodules=none"}},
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
	return strings.Join(found, ", "), nil
}
