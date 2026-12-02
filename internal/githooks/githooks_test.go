//go:build !windows

package githooks

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestInstallWritesOnlyTheGuard(t *testing.T) {
	town := t.TempDir()
	for range 2 {
		dir, err := Install(town)
		if err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(dir)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != 0o700 {
			t.Errorf("dir mode = %o, want 700", got)
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 1 || entries[0].Name() != prePushName {
			t.Errorf("entries = %v, want only %s", entries, prePushName)
		}
	}
}

func TestUntrustedDirectoryIsRefused(t *testing.T) {
	chmod := func(t *testing.T, path string, mode os.FileMode) {
		t.Helper()
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
	}
	for name, spoil := range map[string]func(t *testing.T, dir string){
		"group writable dir":  func(t *testing.T, dir string) { chmod(t, dir, 0o720) },
		"world writable dir":  func(t *testing.T, dir string) { chmod(t, dir, 0o702) },
		"group writable hook": func(t *testing.T, dir string) { chmod(t, filepath.Join(dir, prePushName), 0o720) },
		"missing hook": func(t *testing.T, dir string) {
			if err := os.Remove(filepath.Join(dir, prePushName)); err != nil {
				t.Fatal(err)
			}
		},
		"missing dir": func(t *testing.T, dir string) {
			if err := os.RemoveAll(dir); err != nil {
				t.Fatal(err)
			}
		},
		"symlinked dir": func(t *testing.T, dir string) {
			if err := os.Rename(dir, dir+".real"); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(dir+".real", dir); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir, err := Install(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			spoil(t, dir)
			if err := Verify(dir); err == nil {
				t.Error("Verify accepted the directory")
			}
		})
	}

	if err := checkOwnerAndMode(1, 2, 0o700); err == nil {
		t.Error("another user's directory was accepted")
	}
}

// A refused directory must not leave git running with the repository's hooks,
// or with none.
func TestRefineryEnvFailsClosed(t *testing.T) {
	town := t.TempDir()
	dir, err := Install(town)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o777); err != nil {
		t.Fatal(err)
	}
	if _, err := Install(town); err == nil || !strings.Contains(err.Error(), "writable") {
		t.Errorf("Install error = %v, want a writable refusal", err)
	}
	for name, root := range map[string]string{"writable dir": town, "no town": ""} {
		env := SessionEnv(root)
		if len(env) != 1 || env["GIT_CONFIG_COUNT"] != blockedConfigCount {
			t.Errorf("%s: env = %v, want git blocked", name, env)
		}
	}
}

func TestUnexpectedFilesInTheTrustedDirectory(t *testing.T) {
	for name, tc := range map[string]struct {
		plant      func(dir string) error
		installErr bool // gt cannot remove it, so the directory stays refused
	}{
		"extra hook": {plant: func(dir string) error {
			return os.WriteFile(filepath.Join(dir, "post-checkout"), []byte("#!/bin/sh\n"), 0o700)
		}},
		"extra symlink": {plant: func(dir string) error {
			return os.Symlink("/bin/true", filepath.Join(dir, "pre-commit"))
		}},
		"empty subdirectory": {plant: func(dir string) error { return os.Mkdir(filepath.Join(dir, "d"), 0o700) }},
		"non-empty subdirectory": {installErr: true, plant: func(dir string) error {
			return os.MkdirAll(filepath.Join(dir, "d", "e"), 0o700)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			town := t.TempDir()
			dir, err := Install(town)
			if err != nil {
				t.Fatal(err)
			}
			if err := tc.plant(dir); err != nil {
				t.Fatal(err)
			}
			if err := Verify(dir); err == nil {
				t.Error("Verify accepted a directory with a file gt did not install")
			}
			if _, err := Install(town); (err != nil) != tc.installErr {
				t.Fatalf("Install error = %v, want error: %v", err, tc.installErr)
			}
			if entries, _ := os.ReadDir(dir); !tc.installErr && len(entries) != 1 {
				t.Errorf("entries after Install = %v, want only the guard", entries)
			}
		})
	}
}

// Sessions start concurrently, and one that fails to install runs no git at all.
func TestConcurrentInstallWithAStrayFile(t *testing.T) {
	town := t.TempDir()
	dir, err := Install(town)
	if err != nil {
		t.Fatal(err)
	}
	for round := range 200 {
		for _, name := range []string{".DS_Store", "a", "b"} {
			if err := os.WriteFile(filepath.Join(dir, name), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		start := make(chan struct{})
		errs := make(chan error, 8)
		for range cap(errs) {
			go func() {
				<-start
				_, err := Install(town)
				errs <- err
			}()
		}
		close(start)
		for range cap(errs) {
			if err := <-errs; err != nil {
				t.Errorf("round %d: %v", round, err)
			}
		}
		if t.Failed() {
			return
		}
	}
}

func TestPrePushRefusesABranchHeadIsNotOn(t *testing.T) {
	dir, err := Install(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	repo := t.TempDir()
	if out, err := exec.Command("git", "init", "-q", "-b", "polecat/a/mine", repo).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	sha, zero := strings.Repeat("1", 40), strings.Repeat("0", 40)
	for name, tc := range map[string]struct {
		localRef, localSHA string
		env                []string
		blocked            bool
	}{
		"current branch":   {localRef: "refs/heads/polecat/a/mine", localSHA: sha},
		"another branch":   {localRef: "refs/heads/polecat/b/theirs", localSHA: sha, blocked: true},
		"HEAD refspec":     {localRef: "HEAD", localSHA: sha},
		"deletion":         {localRef: "refs/heads/polecat/b/theirs", localSHA: zero},
		"override":         {localRef: "refs/heads/polecat/b/theirs", localSHA: sha, env: []string{"GT_ALLOW_OFFBRANCH_PUSH=1"}},
		"landing override": {localRef: "refs/heads/polecat/b/theirs", localSHA: sha, env: []string{"GT_INTEGRATION_LAND=1"}, blocked: true},
		"not a polecat":    {localRef: "refs/heads/polecat/b/theirs", localSHA: sha, env: []string{"GT_POLECAT="}},
		"no own worktree":  {localRef: "refs/heads/polecat/b/theirs", localSHA: sha, env: []string{"GT_POLECAT_PATH="}},
	} {
		cmd := exec.Command("bash", filepath.Join(dir, prePushName), "origin", "url")
		cmd.Dir = repo
		cmd.Env = append(append(os.Environ(), "GT_POLECAT=toast", "GT_POLECAT_PATH="+repo, "GT_ALLOW_OFFBRANCH_PUSH=", "GT_INTEGRATION_LAND="), tc.env...)
		remote := "refs/heads/polecat/b/theirs"
		cmd.Stdin = strings.NewReader(tc.localRef + " " + tc.localSHA + " " + remote + " " + zero + "\n")
		out, err := cmd.CombinedOutput()
		if (err != nil) != tc.blocked {
			t.Errorf("%s: err = %v, want blocked = %v\n%s", name, err, tc.blocked, out)
		}
	}
}
