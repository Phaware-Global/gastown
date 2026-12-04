package worker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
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
// worker host, so git never runs with that config: see isolatedGitDir.
// Submodules carry their own, so they are not entered.
//
// The result and the error reach another agent's mail. The only text the agent
// chose that either carries is the first few uncommitted paths, and only those
// namedPaths allows.
//
// It returns when ctx ends even if a filesystem call on the agent's files is
// still blocked; that call is abandoned.
func UnsavedWork(ctx context.Context, worktree string) (string, error) {
	type result struct {
		unsaved string
		err     error
	}
	done := make(chan result, 1)
	go func() {
		unsaved, err := unsavedWork(ctx, worktree)
		done <- result{unsaved, err}
	}()
	select {
	case r := <-done:
		return r.unsaved, r.err
	case <-ctx.Done():
		return "", fmt.Errorf("checking %s: %w", worktree, ctx.Err())
	}
}

func unsavedWork(ctx context.Context, worktree string) (string, error) {
	if worktree == "" {
		return "", nil
	}
	if _, err := os.Stat(worktree); errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	gitDir, err := isolatedGitDir(ctx, worktree)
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
		return string(out), nil
	}

	var found []string
	// "dirty" keeps status from running a second git inside a submodule,
	// which would read the submodule's config.
	status, err := git("status", "--porcelain", "-z", "--untracked-files=all", "--ignore-submodules=dirty")
	if err != nil {
		return "", err
	}
	if paths := statusPaths(status); len(paths) > 0 {
		found = append(found, fmt.Sprintf("%d uncommitted or untracked path(s)%s", len(paths), namedPaths(paths)))
	}
	for _, check := range []struct {
		what string
		args []string
	}{
		{"stash(es)", []string{"stash", "list"}},
		{"unpushed commit(s)", []string{"log", "--format=%h", "HEAD", "--branches", "--not", "--remotes", "--"}},
	} {
		out, err := git(check.args...)
		if err != nil {
			return "", err
		}
		if out = strings.TrimSpace(out); out != "" {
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
		if !absentOrEmptyDir(worktree, path) {
			submodules++
		}
	}
	if submodules > 0 {
		found = append(found, fmt.Sprintf("%d submodule path(s) holding content that is not inspected", submodules))
	}
	return strings.Join(found, ", "), nil
}

// statusPaths lists the paths in `git status --porcelain -z` output.
func statusPaths(out string) []string {
	var paths []string
	fields := strings.Split(out, "\x00")
	for i := 0; i < len(fields); i++ {
		if len(fields[i]) < 4 {
			continue
		}
		paths = append(paths, fields[i][3:])
		// A rename or copy is followed by the path it came from.
		if strings.ContainsAny(fields[i][:2], "RC") {
			i++
		}
	}
	return paths
}

const (
	maxNamedPaths   = 3
	maxNamedPathLen = 100
)

// plainPath matches a path with no space, quote or control character, so a
// name the agent chose cannot pose as part of the message around it.
var plainPath = regexp.MustCompile(`^[A-Za-z0-9._+@/-]+$`)

// namedPaths renders the first few paths for an operator to check. A name that
// is long or not plain is withheld.
func namedPaths(paths []string) string {
	var named []string
	for _, p := range paths {
		if len(named) == maxNamedPaths {
			break
		}
		if len(p) <= maxNamedPathLen && plainPath.MatchString(p) {
			named = append(named, p)
		}
	}
	if len(named) == 0 {
		return " (names withheld)"
	}
	return " (including " + strings.Join(named, ", ") + ")"
}

// absentOrEmptyDir reports whether rel, a path the agent chose, is missing from
// root or is an empty directory in it. Only real directories are opened: opening
// a FIFO blocks, and a symlink or ".." leads outside root.
func absentOrEmptyDir(root, rel string) bool {
	rel = filepath.FromSlash(rel)
	if !filepath.IsLocal(rel) {
		return false
	}
	dir := root
	for _, part := range strings.Split(filepath.Clean(rel), string(filepath.Separator)) {
		dir = filepath.Join(dir, part)
		info, err := os.Lstat(dir)
		if errors.Is(err, fs.ErrNotExist) {
			return true
		}
		if err != nil || !info.IsDir() {
			return false
		}
	}
	files, err := os.ReadDir(dir)
	return err == nil && len(files) == 0
}

// isolatedGitDir makes a scratch git directory holding the worktree repo's
// data (HEAD, objects, refs, index, excludes) but none of its hooks, and of its
// config only the pathSettings booleans, so nothing the repo names as a program
// can be run. The caller removes it.
func isolatedGitDir(ctx context.Context, worktree string) (_ string, err error) {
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
	config := "[core]\n\trepositoryformatversion = 0\n\tbare = false\n"
	settings, err := pathSettings(ctx, worktree, dir)
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(dir, "config"), []byte(config+settings), 0o600); err != nil {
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

// pathSettings returns, as lines of a [core] section, the repo's settings that
// decide which names on disk match the index. Without them status disagrees
// with the agent's own: on a case-insensitive filesystem a file whose name
// differs only in case from its index entry reads as untracked.
//
// git parses the config from stdin, following no includes, and only a boolean
// it printed is carried over. ignorecase stays true only where the disk ignores
// case: elsewhere it would hide an untracked file that differs only in case from
// a tracked one.
func pathSettings(ctx context.Context, worktree, home string) (string, error) {
	root, err := os.OpenRoot(worktree)
	if err != nil {
		return "", err
	}
	defer func() { _ = root.Close() }()
	config, err := readRefFile(root, "config")
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	var settings strings.Builder
	for _, name := range []string{"ignorecase", "precomposeunicode"} {
		cmd := exec.CommandContext(ctx, "git", "config", "--file", "-", "--no-includes", "--type=bool", "--get", "core."+name)
		cmd.Dir = home
		cmd.Env = isolatedGitEnv(home)
		cmd.Stdin = bytes.NewReader(config)
		cmd.WaitDelay = time.Second
		out, err := cmd.Output()
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 1 {
			continue // unset
		}
		if err != nil {
			return "", fmt.Errorf("git config core.%s of %s: %w", name, worktree, err)
		}
		value, err := strconv.ParseBool(strings.TrimSpace(string(out)))
		if err != nil {
			return "", fmt.Errorf("core.%s of %s is not a boolean", name, worktree)
		}
		if name == "ignorecase" {
			value = value && foldsCase(filepath.Join(worktree, ".git"))
		}
		fmt.Fprintf(&settings, "\t%s = %t\n", name, value)
	}
	return settings.String(), nil
}

// foldsCase reports whether the disk holding the git directory repo ignores
// case: HEAD answers to "head" with no entry of that name. The entry check stops
// a hard link the agent made from passing as case folding. Any error reads as
// case-sensitive, which reports more.
func foldsCase(repo string) bool {
	upper, err := os.Lstat(filepath.Join(repo, "HEAD"))
	if err != nil {
		return false
	}
	lower, err := os.Lstat(filepath.Join(repo, "head"))
	if err != nil || !os.SameFile(upper, lower) {
		return false
	}
	entries, err := os.ReadDir(repo)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		if entry.Name() == "head" {
			return false
		}
	}
	return true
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
