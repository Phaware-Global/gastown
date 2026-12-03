package cmd

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"

	"github.com/spf13/cobra"

	"github.com/steveyegge/gastown/internal/config"
	"github.com/steveyegge/gastown/internal/execution"
	"github.com/steveyegge/gastown/internal/socket"
	"github.com/steveyegge/gastown/internal/workspace"
)

// gt worker teardown — the operator's way out for a session that release_idle
// cannot end, such as one on a worker too old to know it. Nothing automatic
// calls Teardown, since it does not look for unsaved work.
var workerTeardownCmd = &cobra.Command{
	Use:   "teardown <rig> <session>",
	Short: "Force-end a worker session, discarding its worktree (operator only)",
	Long: `End a session on a rig's worker WITHOUT checking it for unsaved work.

Anything in the session's worktree that was not pushed or copied elsewhere can
be lost. Save it on the worker first. --force is required.

Use it for a worker too old to release a session. Such a worker applies a pushed
binary only once it holds no session, so to upgrade it:

  gt worker push-binaries <rig>
  gt worker teardown <rig> <session> --force    # for each session it holds`,
	Args: cobra.ExactArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		rigName, session := args[0], args[1]
		force, _ := cmd.Flags().GetBool("force")
		townRoot, err := workspace.FindFromCwdOrError()
		if err != nil {
			return err
		}
		settings, err := config.LoadRigSettings(config.RigSettingsPath(filepath.Join(townRoot, rigName)))
		if err != nil {
			return fmt.Errorf("loading settings for rig %s: %w", rigName, err)
		}
		execCfg := settings.Execution
		if execCfg == nil || execCfg.BackendName() != socket.BackendName {
			return fmt.Errorf("rig %s does not use the socket execution backend", rigName)
		}
		b, err := socket.New(execCfg)
		if err != nil {
			return err
		}
		if err := forceWorkerTeardown(cmd.Context(), b, session, force); err != nil {
			return err
		}
		fmt.Printf("Ended worker session %s\n", session)
		return nil
	},
}

func forceWorkerTeardown(ctx context.Context, b execution.Backend, session string, force bool) error {
	if !force {
		return errors.New("teardown does not check for unsaved work: save the session's worktree on the worker, then re-run with --force")
	}
	return b.Teardown(ctx, execution.Endpoint{Backend: socket.BackendName, ID: session})
}

func init() {
	workerTeardownCmd.Flags().Bool("force", false, "end the session even though its work is not checked")
	workerCmd.AddCommand(workerTeardownCmd)
}
