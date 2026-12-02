//go:build !windows

package daemon

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestSyncWorkspaceRunsNoRepositoryHooks(t *testing.T) {
	for name, dirty := range map[string]bool{"clean tree": false, "dirty tree": true} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("GIT_CONFIG_COUNT", "0")
			tmp := t.TempDir()
			origin, seed, work := filepath.Join(tmp, "o.git"), filepath.Join(tmp, "seed"), filepath.Join(tmp, "work")
			marker := filepath.Join(tmp, "hooks-ran")
			run := func(dir string, args ...string) {
				t.Helper()
				cmd := exec.Command("git", args...)
				cmd.Dir = dir
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("git %v: %v\n%s", args, err, out)
				}
			}
			identify := func(dir string) {
				run(dir, "config", "user.email", "t@example.com")
				run(dir, "config", "user.name", "T")
			}
			write := func(path, content string) {
				t.Helper()
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			run(tmp, "init", "-q", "--bare", "-b", "main", origin)
			run(tmp, "clone", "-q", origin, seed)
			identify(seed)
			for _, hook := range []string{"post-checkout", "post-merge", "pre-rebase", "post-rewrite", "reference-transaction", "post-index-change"} {
				write(filepath.Join(seed, ".githooks", hook), "#!/bin/sh\necho "+hook+" >> '"+marker+"'\n")
			}
			run(seed, "add", ".githooks")
			run(seed, "commit", "-qm", "hooks")
			run(seed, "push", "-q", "origin", "HEAD:main")
			run(tmp, "clone", "-q", origin, work)
			identify(work)
			run(work, "config", "core.hooksPath", ".githooks")
			write(filepath.Join(seed, "new.txt"), "new\n")
			run(seed, "add", "new.txt")
			run(seed, "commit", "-qm", "new")
			run(seed, "push", "-q", "origin", "HEAD:main")
			if dirty {
				write(filepath.Join(work, "local.txt"), "dirty\n")
			}

			testDaemon().syncWorkspace(work)

			if ran, err := os.ReadFile(marker); err == nil {
				t.Errorf("repository hooks ran during sync:\n%s", ran)
			}
			if _, err := os.Stat(filepath.Join(work, "new.txt")); err != nil {
				t.Errorf("sync did not pull: %v", err)
			}
			// Control: the same hooks do run for ordinary git here.
			run(work, "checkout", "-q", "-b", "control")
			if _, err := os.Stat(marker); err != nil {
				t.Error("control: planted hooks never run, so the test proves nothing")
			}
		})
	}
}
