package cmd

import (
	"errors"
	"fmt"
	"os"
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
--selftest runs a canary in the sandbox in place of a command.`,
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

// runReviewerExecSandbox runs args in the rig's sandbox. The settings come from
// the rig the working directory belongs to, which is also the checkout mounted.
func runReviewerExecSandbox(cmd *cobra.Command, args []string) error {
	cmd.SilenceUsage, cmd.SilenceErrors = true, true
	if reviewerExecSelftest {
		args = reviewer.SandboxSelftest
	}
	_, _, _, reviewCfg, err := loadRigReviewConfig()
	if err == nil {
		var checkout string
		if checkout, err = os.Getwd(); err == nil {
			var sandbox *config.ReviewSandboxConfig
			if reviewCfg != nil {
				sandbox = reviewCfg.Sandbox
			}
			var code int
			code, err = reviewer.RunSandbox(reviewer.SandboxOptions{
				Config: sandbox, Checkout: checkout, Timeout: reviewerExecTimeout, OutDir: reviewerExecOut,
			}, args, os.Stdout, os.Stderr)
			if err == nil && code != 0 {
				return NewSilentExit(code)
			}
		}
	}
	if err != nil {
		var unavailable *reviewer.SandboxUnavailableError
		reason := err.Error()
		if errors.As(err, &unavailable) {
			reason = unavailable.Reason
		}
		fmt.Fprintf(os.Stderr, "gt reviewer exec: sandbox unavailable (%s); PR command not run\n", reason)
		return NewSilentExit(reviewer.SandboxUnavailableExit)
	}
	return nil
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
