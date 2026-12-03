package cmd

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"github.com/spf13/cobra"
	"github.com/steveyegge/gastown/internal/config"
	"github.com/steveyegge/gastown/internal/reviewer"
	"github.com/steveyegge/gastown/internal/workspace"
)

var reviewerExecCmd = &cobra.Command{
	Use:   "exec -- <command> [args...]",
	Short: "Run PR code without the town's secrets or services",
	Long: `Run a command that executes code from a pull request checkout, such as its
tests or build scripts, without the town's secrets or services.

This is the only way the Reviewer runs PR code, and its guard allows only tests
and builds named directly (see "gt tap guard reviewer-exec --help").

The command starts in a private temporary directory, not in the checkout, so
name the checkout: it is in GT_PR_CHECKOUT, and "$PWD" in your own shell.

  gt reviewer exec -- go -C "$PWD" test ./...
  gt reviewer exec -- npm --prefix "$PWD" test

The gt on PATH must honor GT_DOLT_FORCE_PORT: an older one that PR code starts
would still reach the town's Dolt server.

It inherits only the variables builds and tests need (PATH, locale, TMPDIR, Go
and cgo settings), so no tokens, SSH agent or askpass program. HOME and
GH_CONFIG_DIR are empty private directories, removed afterwards. The Go path and
caches stay where they are. TMUX_TMPDIR is private, and the Dolt port of gt and
bd is forced to one nothing listens on.

A program named without a path is looked up on the command's PATH, and a
relative path is one in the checkout. Of the tools run through a version
manager's shim, only the Go toolchain is sure to work: the manager's settings and
installs are found through HOME.

This guards against accidents and casual reads, not hostile code: the command
runs as the same user, so it can still read credentials by absolute path or from
the OS keychain, read other processes' environments, write files (the town's and
the Go caches included) and reach the town's servers by name.

The rig's review.exec_env setting adds compiler variables (CC, CXX, CGO_*) to that
environment, for hosts that need flags to build cgo code. It is read from the
rig's settings, never from the checkout.

The exit code is the command's.`,
	Args: cobra.MinimumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		townRoot, _ := workspace.FindFromCwd() // outside a town there are no configured names
		checkout, _ := os.Getwd()
		extra, err := reviewerExecEnv(townRoot, checkout)
		if err != nil {
			return err
		}
		code, err := reviewer.RunPRCommandWithEnv(args, config.ConfiguredSecretEnvNames(townRoot), extra, os.Stdin, os.Stdout, os.Stderr)
		if err != nil {
			return err
		}
		if code != 0 {
			// The command's own output is the report; add nothing to it.
			cmd.SilenceUsage, cmd.SilenceErrors = true, true
			return NewSilentExit(code)
		}
		return nil
	},
}

func init() {
	// The command's own flags are not ours, with or without "--".
	reviewerExecCmd.Flags().SetInterspersed(false)
	reviewerCmd.AddCommand(reviewerExecCmd)
}

// reviewerExecEnv returns the NAME=value entries of the rig's review.exec_env,
// for the rig that checkout is under. The rig's settings file must lie outside
// the checkout's work tree: a PR could otherwise carry a file where the town
// root is looked for, and so choose the compiler.
func reviewerExecEnv(townRoot, checkout string) ([]string, error) {
	if townRoot == "" || checkout == "" {
		return nil, nil
	}
	rel, err := filepath.Rel(townRoot, checkout)
	if err != nil {
		return nil, nil
	}
	rig, _, _ := strings.Cut(filepath.ToSlash(rel), "/")
	if rig == "" || rig == "." || rig == ".." {
		return nil, nil
	}
	path := config.RigSettingsPath(filepath.Join(townRoot, rig))
	settings, err := config.LoadRigSettings(path)
	if errors.Is(err, config.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("loading rig review settings: %w", err)
	}
	if settings.Review == nil || len(settings.Review.ExecEnv) == 0 {
		return nil, nil
	}
	top, err := exec.Command("git", "-C", checkout, "rev-parse", "--show-toplevel").Output() //nolint:gosec // fixed arguments
	if err != nil {
		return nil, fmt.Errorf("review.exec_env: cannot tell where the checkout is: %w", err)
	}
	if inside(strings.TrimSpace(string(top)), path) {
		return nil, fmt.Errorf("review.exec_env: %s is inside the checkout, so it is not trusted", path)
	}
	names := make([]string, 0, len(settings.Review.ExecEnv))
	for name := range settings.Review.ExecEnv {
		names = append(names, name)
	}
	sort.Strings(names)
	env := make([]string, 0, len(names))
	for _, name := range names {
		env = append(env, name+"="+settings.Review.ExecEnv[name])
	}
	return env, nil
}

// inside reports whether path is dir or lies under it, with symlinks resolved.
func inside(dir, path string) bool {
	real := func(p string) string {
		if r, err := filepath.EvalSymlinks(p); err == nil {
			return r
		}
		return filepath.Clean(p)
	}
	rel, err := filepath.Rel(real(dir), real(path))
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
