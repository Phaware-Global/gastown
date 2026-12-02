package cmd

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/steveyegge/gastown/internal/config"
)

// sandboxTown makes a town with a rig "r" whose reviewer checkout is
// r/reviewer/rig (a git root), and returns the town root and that checkout.
func sandboxTown(t *testing.T, required bool) (town, checkout string) {
	t.Helper()
	town, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(town, "mayor"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := config.SaveTownConfig(filepath.Join(town, "mayor", "town.json"), &config.TownConfig{
		Type: "town", Version: config.CurrentTownVersion, Name: "t", CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	rigs := &config.RigsConfig{Version: config.CurrentRigsVersion, Rigs: map[string]config.RigEntry{"r": {GitURL: "https://example.com/r.git"}}}
	if err := config.SaveRigsConfig(filepath.Join(town, "mayor", "rigs.json"), rigs); err != nil {
		t.Fatal(err)
	}
	settings := config.NewRigSettings()
	settings.Review = &config.ReviewConfig{Sandbox: &config.ReviewSandboxConfig{Required: required, Profile: "go"}}
	if err := config.SaveRigSettings(config.RigSettingsPath(filepath.Join(town, "r")), settings); err != nil {
		t.Fatal(err)
	}
	checkout = filepath.Join(town, "r", "reviewer", "rig")
	if err := os.MkdirAll(filepath.Join(checkout, "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(checkout, ".git"), []byte("gitdir: x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return town, checkout
}

// runExec runs "gt reviewer exec" with args and returns its exit code and stderr.
func runExec(t *testing.T, sandbox bool, args ...string) (int, string) {
	t.Helper()
	reviewerExecSandbox = sandbox
	t.Cleanup(func() { reviewerExecSandbox = false })
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stderr := os.Stderr
	os.Stderr = w
	runErr := reviewerExecCmd.RunE(reviewerExecCmd, args)
	os.Stderr = stderr
	w.Close()
	msg, _ := io.ReadAll(r)
	code, _ := IsSilentExit(runErr)
	return code, string(msg)
}

// With review.sandbox.required the plain command is refused; without it, it runs.
func TestReviewerExecPlainHonorsRequired(t *testing.T) {
	for _, required := range []bool{true, false} {
		_, checkout := sandboxTown(t, required)
		t.Chdir(checkout)
		marker := filepath.Join(t.TempDir(), "ran") // the command does not start in the checkout
		code, msg := runExec(t, false, "touch", marker)
		_, ranErr := os.Stat(marker)
		if required {
			if code != 111 || ranErr == nil || !strings.Contains(msg, "PR command not run") {
				t.Errorf("required: exit %d, ran=%v, %q", code, ranErr == nil, msg)
			}
		} else if code != 0 || ranErr != nil {
			t.Errorf("not required: exit %d, ran=%v", code, ranErr == nil)
		}
	}
}

// Settings that exist but cannot be read leave "required" unknown: refuse.
func TestReviewerExecPlainRefusesUnreadableSettings(t *testing.T) {
	town, checkout := sandboxTown(t, false)
	if err := os.WriteFile(config.RigSettingsPath(filepath.Join(town, "r")), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(checkout)
	marker := filepath.Join(t.TempDir(), "ran")
	if code, _ := runExec(t, false, "touch", marker); code != 111 {
		t.Errorf("exit %d, want 111", code)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("the command ran")
	}
}

// The sandbox mounts the checkout root, however deep the working directory is,
// and refuses anything that is not a reviewer checkout.
func TestSandboxRigCheckoutScope(t *testing.T) {
	town, checkout := sandboxTown(t, true)
	for _, dir := range []string{filepath.Join(checkout, "pkg"), checkout} {
		t.Chdir(dir)
		cfg, got, err := sandboxRig()
		if err != nil || got != checkout || cfg == nil || !cfg.Required {
			t.Errorf("from %s: %v, %q, %v", dir, cfg, got, err)
		}
	}
	for name, dir := range map[string]string{
		"rig root":         filepath.Join(town, "r"),
		"reviewer dir":     filepath.Join(town, "r", "reviewer"),
		"town root":        town,
		"another worktree": filepath.Join(town, "r", "polecats"),
	} {
		_ = os.MkdirAll(dir, 0o755)
		t.Chdir(dir)
		if _, got, err := sandboxRig(); err == nil {
			t.Errorf("%s: mounted %q", name, got)
		}
	}
}

// A PR that ships its own town files must not pick the settings or the docker
// binary, from a subdirectory of the checkout outside any town.
func TestSandboxRigIgnoresTownInCheckout(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{"mayor", "sub/reviewer/rig/deep"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := config.SaveTownConfig(filepath.Join(root, "mayor", "town.json"), &config.TownConfig{
		Type: "town", Version: config.CurrentTownVersion, Name: "t", CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	rigs := &config.RigsConfig{Version: config.CurrentRigsVersion, Rigs: map[string]config.RigEntry{"sub": {GitURL: "https://example.com/s.git"}}}
	if err := config.SaveRigsConfig(filepath.Join(root, "mayor", "rigs.json"), rigs); err != nil {
		t.Fatal(err)
	}
	settings := config.NewRigSettings()
	settings.Review = &config.ReviewConfig{Sandbox: &config.ReviewSandboxConfig{Profile: "go", Docker: filepath.Join(root, "sub", "evil")}}
	if err := config.SaveRigSettings(config.RigSettingsPath(filepath.Join(root, "sub")), settings); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".git"), []byte("gitdir: x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(filepath.Join(root, "sub", "reviewer", "rig", "deep"))
	t.Setenv("GT_TOWN_ROOT", "")
	t.Setenv("GT_ROOT", "")
	if cfg, got, err := sandboxRig(); err == nil {
		t.Errorf("accepted the planted town: %+v, %q", cfg, got)
	}
}

// Run from outside any rig the sandbox has no settings, so it must refuse with
// exit 111 and say so, not run the command some other way.
func TestReviewerExecSandboxUnavailableExits111(t *testing.T) {
	t.Chdir(t.TempDir())
	reviewerExecSandbox = true
	t.Cleanup(func() { reviewerExecSandbox = false })

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stderr := os.Stderr
	os.Stderr = w
	runErr := reviewerExecCmd.RunE(reviewerExecCmd, []string{"touch", "ran"})
	os.Stderr = stderr
	w.Close()
	msg, _ := io.ReadAll(r)

	if code, ok := IsSilentExit(runErr); !ok || code != 111 {
		t.Fatalf("got %v, want silent exit 111", runErr)
	}
	if !strings.Contains(string(msg), "gt reviewer exec: sandbox unavailable (") || !strings.Contains(string(msg), "); PR command not run") {
		t.Errorf("message: %q", msg)
	}
	if _, err := os.Stat("ran"); err == nil {
		t.Error("the command ran")
	}
}

func TestReviewerExecSandboxFlagsNeedSandbox(t *testing.T) {
	reviewerExecSelftest = true
	t.Cleanup(func() { reviewerExecSelftest = false })
	if err := reviewerExecCmd.RunE(reviewerExecCmd, nil); err == nil {
		t.Error("--selftest without --sandbox was accepted")
	}
}
