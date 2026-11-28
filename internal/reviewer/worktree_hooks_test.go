//go:build !windows

package reviewer

import (
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/steveyegge/gastown/internal/rig"
)

func TestReviewerWorktreeDisablesHooksInItsOwnConfig(t *testing.T) {
	run := func(t *testing.T, dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_CONFIG_COUNT=0", "GIT_CONFIG_GLOBAL=/dev/null",
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	for _, bare := range []bool{true, false} {
		for _, existing := range []bool{false, true} {
			name := map[bool]string{true: "bare source", false: "clone source"}[bare] +
				map[bool]string{true: ", existing worktree", false: ", new worktree"}[existing]
			t.Run(name, func(t *testing.T) {
				t.Setenv("GIT_CONFIG_COUNT", "0")
				rigPath := t.TempDir()
				seed := filepath.Join(rigPath, "seed")
				run(t, rigPath, "init", "-q", "-b", "main", seed)
				run(t, seed, "commit", "-q", "--allow-empty", "-m", "base")
				source := filepath.Join(rigPath, ".repo.git")
				if bare {
					run(t, rigPath, "clone", "-q", "--bare", seed, source)
				} else {
					source = filepath.Join(rigPath, "mayor", "rig")
					run(t, rigPath, "clone", "-q", seed, source)
				}
				run(t, source, "config", "core.hooksPath", ".githooks")
				other := filepath.Join(rigPath, "other")
				run(t, source, "worktree", "add", "-q", "--detach", other, "main")

				m := NewManager(&rig.Rig{Name: "r", Path: rigPath})
				m.output = io.Discard
				if existing {
					run(t, source, "worktree", "add", "-q", "--detach", m.rigDir(), "main")
				}
				dir, err := m.ensureWorktree()
				if err != nil {
					t.Fatal(err)
				}

				if got := run(t, dir, "config", "--get", "core.hooksPath"); got != "/dev/null" {
					t.Errorf("reviewer core.hooksPath = %q, want /dev/null", got)
				}
				if got := run(t, other, "config", "--get", "core.hooksPath"); got != ".githooks" {
					t.Errorf("other worktree core.hooksPath = %q, want .githooks", got)
				}
				for _, wt := range []string{dir, other} {
					run(t, wt, "status", "--porcelain")
				}
				if got := run(t, source, "rev-parse", "--is-bare-repository"); got != map[bool]string{true: "true", false: "false"}[bare] {
					t.Errorf("source is-bare = %s after configuring the worktree", got)
				}
			})
		}
	}
}
