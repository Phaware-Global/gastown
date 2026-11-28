package git

import (
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/gofrs/flock"
)

// EnableWorktreeConfig turns on extensions.worktreeConfig for the repository that
// worktreePath belongs to. Once the extension is on, every linked worktree reads
// the common config as its own, so a core.bare=true left there makes all of them
// fail with "this operation must be run in a work tree". As git's own
// sparse-checkout does, core.bare is therefore moved to the main worktree's
// config.worktree first; each step leaves linked worktrees usable.
//
// Sibling polecats are set up concurrently, so the migration runs under a file lock
// in the common git dir, and each write retries while another git process holds
// config.lock. If the extension still cannot be enabled, core.bare is put back so
// the repository is not left reading as non-bare.
func EnableWorktreeConfig(worktreePath string) error {
	out, err := exec.Command("git", "-C", worktreePath, "rev-parse", "--git-common-dir").Output()
	if err != nil {
		return fmt.Errorf("finding the git common dir of %s: %w", worktreePath, err)
	}
	commonDir := strings.TrimSpace(string(out))
	if !filepath.IsAbs(commonDir) {
		commonDir = filepath.Join(worktreePath, commonDir)
	}
	commonConfig := filepath.Join(commonDir, "config")
	get := func(key string) string {
		out, _ := exec.Command("git", "config", "--file", commonConfig, "--get", key).Output()
		return strings.TrimSpace(string(out))
	}
	if get("extensions.worktreeConfig") == "true" {
		return nil
	}

	lock := flock.New(filepath.Join(commonDir, "gt-worktree-config.lock"))
	if err := lock.Lock(); err != nil {
		return fmt.Errorf("locking %s: %w", commonDir, err)
	}
	defer func() { _ = lock.Unlock() }()
	if get("extensions.worktreeConfig") == "true" {
		return nil // a sibling finished the migration while we waited
	}

	if get("core.worktree") != "" {
		return fmt.Errorf("not enabling per-worktree git config: %s sets core.worktree", commonConfig)
	}
	set := func(file string, args ...string) error {
		var out []byte
		var err error
		for attempt := 0; attempt < gitConfigLockRetries; attempt++ {
			out, err = exec.Command("git", append([]string{"config", "--file", file}, args...)...).CombinedOutput()
			if err == nil || !strings.Contains(string(out), "could not lock config file") {
				break
			}
			time.Sleep(gitConfigLockBackoff)
		}
		if err != nil {
			return fmt.Errorf("git config %s in %s: %w: %s", strings.Join(args, " "), file, err, strings.TrimSpace(string(out)))
		}
		return nil
	}
	bare := get("core.bare")
	if bare != "" {
		if err := set(filepath.Join(commonDir, "config.worktree"), "core.bare", bare); err != nil {
			return err
		}
		if err := set(commonConfig, "--unset", "core.bare"); err != nil {
			return err
		}
	}
	if err := set(commonConfig, "extensions.worktreeConfig", "true"); err != nil {
		if bare != "" {
			_ = set(commonConfig, "core.bare", bare)
		}
		return err
	}
	return nil
}

// git holds config.lock only for the duration of one write, so a short wait clears it.
const (
	gitConfigLockRetries = 20
	gitConfigLockBackoff = 50 * time.Millisecond
)
