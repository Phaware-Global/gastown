package cmd

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
)

func writeExecEnvSettings(t *testing.T, dir, execEnv string) string {
	t.Helper()
	path := filepath.Join(dir, "settings", "config.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	body := `{"type":"rig-settings","version":1,"review":{"exec_env":` + execEnv + `}}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func initGitDir(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "-C", dir, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
}

// The rig's setting reaches the command, read from the rig's own settings
// with the checkout under it.
func TestReviewerExecEnvReadsTheRigSettings(t *testing.T) {
	town := t.TempDir()
	writeExecEnvSettings(t, filepath.Join(town, "rig"), `{"CGO_CPPFLAGS":"-I/x","CC":"clang"}`)
	checkout := filepath.Join(town, "rig", "reviewer", "rig")
	initGitDir(t, checkout)

	got, err := reviewerExecEnv(town, checkout)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"CC=clang", "CGO_CPPFLAGS=-I/x"}; !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

// A PR cannot set it: a settings file in the checkout is not read, even when
// the checkout also carries what looks like a town root.
func TestReviewerExecEnvIgnoresSettingsInTheCheckout(t *testing.T) {
	town := t.TempDir()
	checkout := filepath.Join(town, "rig", "reviewer", "rig")
	initGitDir(t, checkout)
	// The checkout's own copy of the rig layout, with a subdirectory as the
	// "rig" a spoofed town root would name.
	writeExecEnvSettings(t, filepath.Join(checkout, "sub"), `{"CC":"./evil"}`)
	if err := os.MkdirAll(filepath.Join(checkout, "sub", "deeper"), 0o700); err != nil {
		t.Fatal(err)
	}

	got, err := reviewerExecEnv(filepath.Join(checkout), filepath.Join(checkout, "sub", "deeper"))
	if err == nil {
		t.Errorf("read %v from settings inside the checkout", got)
	}
	// Nothing at the real town's rig: no setting.
	if got, err := reviewerExecEnv(town, checkout); err != nil || got != nil {
		t.Errorf("got %v, %v with no rig settings", got, err)
	}
}

// A name outside CC, CXX and CGO_* stops the settings from loading.
func TestReviewerExecEnvRefusesOtherNames(t *testing.T) {
	for _, name := range []string{"PATH", "GOFLAGS", "LD_PRELOAD", "DYLD_INSERT_LIBRARIES", "GOTOOLCHAIN", "BASH_ENV", "cgo_cppflags", "CCX", "CGO", "CGO_"} {
		town := t.TempDir()
		writeExecEnvSettings(t, filepath.Join(town, "rig"), `{"`+name+`":"x"}`)
		checkout := filepath.Join(town, "rig", "reviewer", "rig")
		initGitDir(t, checkout)
		if got, err := reviewerExecEnv(town, checkout); err == nil {
			t.Errorf("%s was accepted: %v", name, got)
		}
	}
}
