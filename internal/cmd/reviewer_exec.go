package cmd

import (
	"os"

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

The exit code is the command's.`,
	Args: cobra.MinimumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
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

func init() {
	// The command's own flags are not ours, with or without "--".
	reviewerExecCmd.Flags().SetInterspersed(false)
	reviewerCmd.AddCommand(reviewerExecCmd)
}
