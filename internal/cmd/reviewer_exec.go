package cmd

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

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

The exit code is the command's.

With --sandbox the command runs instead in a container with no network, as a
different user, on a read-only copy of the checkout, with the Go module cache
read-only and scratch space in memory. The container and its mounts are built
from the rig's review.sandbox settings alone. If the sandbox cannot be used the
command is not run, and the exit code is 111; it never runs unsandboxed.
--selftest runs a canary in the sandbox in place of a command.

With review.sandbox.required set for the rig, the command is refused (exit 111)
without --sandbox. Run from inside the reviewer's checkout, the sandbox mounts
that checkout only, and reads its settings from the town's rig registry, never
from files in the checkout.`,
	Args: func(cmd *cobra.Command, args []string) error {
		if len(args) == 0 && !reviewerExecSelftest {
			return errors.New("requires a command to run")
		}
		return nil
	},
	RunE: func(cmd *cobra.Command, args []string) error {
		if reviewerExecSandbox {
			return runReviewerExecSandbox(cmd, args)
		}
		if reviewerExecSelftest || reviewerExecOut != "" || reviewerExecTimeout != 0 {
			return errors.New("--selftest, --out and --timeout need --sandbox")
		}
		townRoot, _ := workspace.FindFromCwd() // outside a town there are no configured names
		if required, err := sandboxRequired(townRoot); err != nil || required {
			reason := "review.sandbox.required is set; use --sandbox"
			if err != nil {
				reason = err.Error()
			}
			fmt.Fprintf(os.Stderr, "gt reviewer exec: %s; PR command not run\n", reason)
			cmd.SilenceUsage, cmd.SilenceErrors = true, true
			return NewSilentExit(reviewer.SandboxUnavailableExit)
		}
		code, err := reviewer.RunPRCommand(args, config.ConfiguredSecretEnvNames(townRoot), os.Stdin, os.Stdout, os.Stderr)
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

var (
	reviewerExecSandbox  bool
	reviewerExecSelftest bool
	reviewerExecTimeout  time.Duration
	reviewerExecOut      string
)

// rigSandboxSettings returns the review settings of the rig the working
// directory is in, or none when it is not in one. A settings file that cannot be
// read is an error: whether it requires the sandbox is then unknown.
func rigSandboxSettings(townRoot string) (rigPath string, cfg *config.ReviewSandboxConfig, err error) {
	rigName, err := inferRigFromCwd(townRoot)
	if err != nil {
		return "", nil, nil
	}
	if _, r, err := getRig(rigName); err == nil {
		rigPath = r.Path
	} else {
		return "", nil, nil
	}
	settings, err := config.LoadRigSettings(config.RigSettingsPath(rigPath))
	if err != nil && !errors.Is(err, config.ErrNotFound) {
		return rigPath, nil, fmt.Errorf("rig settings unreadable: %w", err)
	}
	if settings != nil && settings.Review != nil {
		cfg = settings.Review.Sandbox
	}
	return rigPath, cfg, nil
}

// sandboxRequired reports whether the rig of the working directory allows PR
// code to run only in the sandbox.
func sandboxRequired(townRoot string) (bool, error) {
	if townRoot == "" {
		return false, nil
	}
	_, cfg, err := rigSandboxSettings(townRoot)
	return cfg != nil && cfg.Required, err
}

// sandboxRig finds what a sandboxed run is built from: the rig's settings and the
// checkout to mount. The checkout is the git root of the working directory, and
// must be one of the reviewer's own, under the rig's reviewer directory. A town,
// rig or settings a PR plants inside its checkout therefore never match: the
// checkout is not under the planted rig's reviewer directory.
func sandboxRig() (*config.ReviewSandboxConfig, string, error) {
	cwd, err := os.Getwd()
	if err != nil {
		return nil, "", err
	}
	townRoot, err := workspace.FindFromCwdOrError()
	if err != nil {
		return nil, "", err
	}
	info := detectRole(cwd, townRoot)
	if info.Role != RoleReviewer || info.Rig == "" {
		return nil, "", errors.New("not inside the reviewer's checkout")
	}
	rigPath, cfg, err := rigSandboxSettings(townRoot)
	if err != nil {
		return nil, "", err
	}
	if rigPath == "" {
		return nil, "", errors.New("no rig for the working directory")
	}
	root, err := filepath.EvalSymlinks(cwd)
	if err != nil {
		return nil, "", err
	}
	for ; ; root = filepath.Dir(root) {
		if _, err := os.Lstat(filepath.Join(root, ".git")); err == nil {
			break
		}
		if root == filepath.Dir(root) {
			return nil, "", errors.New("not inside a git checkout")
		}
	}
	if !reviewer.PathWithin(filepath.Join(rigPath, "reviewer"), root) || root == filepath.Join(rigPath, "reviewer") {
		return nil, "", fmt.Errorf("checkout %s is not under the rig's reviewer directory", root)
	}
	return cfg, root, nil
}

// runReviewerExecSandbox runs args in the rig's sandbox.
func runReviewerExecSandbox(cmd *cobra.Command, args []string) error {
	cmd.SilenceUsage, cmd.SilenceErrors = true, true
	if reviewerExecSelftest {
		args = reviewer.SandboxSelftest
	}
	sandbox, checkout, err := sandboxRig()
	var unavailable *reviewer.SandboxUnavailableError
	var runErr *reviewer.SandboxRunError
	if err == nil {
		var code int
		code, err = reviewer.RunSandbox(reviewer.SandboxOptions{
			Config: sandbox, Checkout: checkout, Timeout: reviewerExecTimeout, OutDir: reviewerExecOut,
		}, args, os.Stdout, os.Stderr)
		if err == nil && code != 0 {
			return NewSilentExit(code)
		}
	}
	if err == nil {
		return nil
	}
	if errors.As(err, &unavailable) {
		err = errors.New(unavailable.Reason)
	} else if errors.As(err, &runErr) {
		// The container may have run the command: not a refusal.
		fmt.Fprintf(os.Stderr, "gt reviewer exec: sandbox run failed (%v); the command may have run\n", runErr)
		return NewSilentExit(1)
	}
	fmt.Fprintf(os.Stderr, "gt reviewer exec: sandbox unavailable (%s); PR command not run\n", err)
	return NewSilentExit(reviewer.SandboxUnavailableExit)
}

func init() {
	reviewerExecCmd.Flags().BoolVar(&reviewerExecSandbox, "sandbox", false, "run the command in the rig's container sandbox")
	reviewerExecCmd.Flags().BoolVar(&reviewerExecSelftest, "selftest", false, "with --sandbox, check the sandbox from inside instead of running a command")
	reviewerExecCmd.Flags().DurationVar(&reviewerExecTimeout, "timeout", 0, "with --sandbox, how long the command may run (default: review.sandbox.timeout)")
	reviewerExecCmd.Flags().StringVar(&reviewerExecOut, "out", "", "with --sandbox, a directory to receive the files the command writes to /out")
	// The command's own flags are not ours, with or without "--".
	reviewerExecCmd.Flags().SetInterspersed(false)
	reviewerCmd.AddCommand(reviewerExecCmd)
}
