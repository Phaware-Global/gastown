package cmd

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/steveyegge/gastown/internal/git"
	"github.com/steveyegge/gastown/internal/githooks"
)

// gt done retries a failed push from the bare repo or mayor/rig, whose HEAD is
// the default branch by design. The trusted pre-push must let those through and
// still refuse an off-branch push from the polecat's own worktree.
func TestDonePushFallbacksWorkInAReviewFixSession(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the hook needs a POSIX shell")
	}
	t.Setenv("GIT_CONFIG_COUNT", "0")
	root := t.TempDir()
	run := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.com"}, args...)...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	origin, bare := filepath.Join(root, "origin.git"), filepath.Join(root, "rig", ".repo.git")
	mayor, worktree := filepath.Join(root, "rig", "mayor", "rig"), filepath.Join(root, "rig", "polecats", "toast")
	const branch = "polecat/other/work"
	run(root, "init", "-q", "--bare", "-b", "main", origin)
	run(root, "clone", "-q", origin, mayor)
	run(mayor, "commit", "-q", "--allow-empty", "-m", "base")
	run(mayor, "push", "-q", "origin", "HEAD:main")
	run(root, "clone", "-q", "--bare", origin, bare)
	run(bare, "worktree", "add", "-q", "-b", branch, worktree, "main")
	run(worktree, "commit", "-q", "--allow-empty", "-m", "fix")
	run(mayor, "fetch", "-q", bare, branch+":"+branch)

	env, err := githooks.Env(root)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range env {
		t.Setenv(k, v)
	}
	t.Setenv("GT_POLECAT", "toast")
	t.Setenv("GT_POLECAT_PATH", worktree)
	t.Setenv("GT_ALLOW_OFFBRANCH_PUSH", "")

	subdir := filepath.Join(worktree, "sub")
	if err := os.Mkdir(subdir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Each case publishes to its own ref, so every push reaches the hook.
	push := func(name string, g *git.Git, blocked bool) {
		t.Helper()
		refspec := branch + ":polecat/test/" + name
		if err := (doneWork{}).push(g, refspec); (err != nil) != blocked {
			t.Errorf("%s: err = %v, want blocked = %v", name, err, blocked)
		}
		if !blocked {
			return
		}
		// It is this guard that blocks: its override lets the push through.
		t.Setenv("GT_ALLOW_OFFBRANCH_PUSH", "1")
		if err := (doneWork{}).push(g, refspec); err != nil {
			t.Errorf("%s with the override: %v", name, err)
		}
		t.Setenv("GT_ALLOW_OFFBRANCH_PUSH", "")
	}

	push("own-worktree", git.NewGit(worktree), false)
	// The bare repo fallback runs from the session's cwd.
	t.Chdir(worktree)
	push("bare-repo", git.NewGitWithDir(bare, ""), false)
	push("mayor-rig", git.NewGit(mayor), false)

	run(worktree, "switch", "-q", "-c", "elsewhere")
	push("off-branch", git.NewGit(worktree), true)
	push("off-branch-subdir", git.NewGit(subdir), true)
	push("bare-repo-off-branch", git.NewGitWithDir(bare, ""), false)

	t.Chdir(root)
	if err := os.RemoveAll(worktree); err != nil {
		t.Fatal(err)
	}
	push("cwd-gone", git.NewGit(mayor), false)
}
