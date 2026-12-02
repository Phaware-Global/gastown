package git

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/steveyegge/gastown/internal/constants"
	"github.com/steveyegge/gastown/internal/util"
)

// SetHooksPathForProcess makes every git run by this process and its children,
// including git started by gh or a shell, take its hooks from dir.
func SetHooksPathForProcess(dir string) error {
	for k, v := range constants.GitHooksPathEnv(dir, os.Getenv) {
		if err := os.Setenv(k, v); err != nil {
			return fmt.Errorf("setting git hooks path: %w", err)
		}
	}
	return nil
}

// DisableHooksInWorktree sets core.hooksPath to run no hook in the config of
// the worktree at dir alone, so git run there without a session's environment
// runs none either. dir must be the top of a checkout.
func DisableHooksInWorktree(dir string) error {
	// Without its own .git, git would configure whatever repository encloses dir.
	if _, err := os.Stat(filepath.Join(dir, ".git")); err != nil {
		return fmt.Errorf("disabling hooks: %s is not a checkout: %w", dir, err)
	}
	if err := EnableWorktreeConfig(dir); err != nil {
		return fmt.Errorf("disabling hooks in %s: %w", dir, err)
	}
	cmd := exec.Command("git", "-C", dir, "config", "--worktree", "core.hooksPath", constants.NoHooksPath)
	util.SetDetachedProcessGroup(cmd)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("disabling hooks in %s: %w: %s", dir, err, strings.TrimSpace(string(out)))
	}
	return nil
}
