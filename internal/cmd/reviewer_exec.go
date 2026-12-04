package cmd

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/steveyegge/gastown/internal/config"
	"github.com/steveyegge/gastown/internal/constants"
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
relative path is one in the checkout. A version manager's shims find their
settings and installs through HOME, so only the Go toolchain and, for node, npm,
npx, pnpm and yarn, the node in use are sure to work. That is the node chosen
outside the checkout, not one the checkout pins. Corepack's cache stays where it
is.

This guards against accidents and casual reads, not hostile code: the command
runs as the same user, so it can still read credentials by absolute path or from
the OS keychain, read other processes' environments, write files (the town's and
the Go caches included) and reach the town's servers by name.

The rig's review.exec_env setting adds compiler variables (CC, CXX, CGO_*) to that
environment, for hosts that need flags to build cgo code. It is read from the
rig's settings, never from the checkout.

The exit code is the command's.

With --sandbox the command runs instead in a container with no network, as a
different user, on a read-only copy of the checkout's tracked files (untracked
and ignored files never enter it), in the matching subdirectory of the copy when
run from one, with the Go module cache
read-only and scratch space in memory. The container and its mounts are built
from the rig's review.sandbox settings alone. If the sandbox cannot be used the
command is not run, and the exit code is 111; it never runs unsandboxed.
--selftest runs a canary in the sandbox and takes no command.

With review.sandbox.required set for the session's rig (GT_RIG, or the rig of the
reviewer directory it runs in), the command is refused (exit 111) without
--sandbox, wherever it is run and whatever it targets. When the rig is unknown,
any rig that requires the sandbox refuses it, and so does a registry or settings
file that cannot be read. Run from inside the reviewer's checkout, the sandbox
mounts that checkout only, and reads its settings from the town's rig registry,
never from files in the checkout.`,
	Args: func(cmd *cobra.Command, args []string) error {
		if len(args) == 0 && !reviewerExecSelftest {
			return errors.New("requires a command to run")
		}
		return nil
	},
	RunE: func(cmd *cobra.Command, args []string) error {
		if reviewerExecSelftest && len(args) > 0 {
			fmt.Fprintln(os.Stderr, "gt reviewer exec: --selftest takes no command; PR command not run")
			cmd.SilenceUsage, cmd.SilenceErrors = true, true
			return NewSilentExit(2)
		}
		if reviewerExecSandbox {
			return runReviewerExecSandbox(cmd, args)
		}
		if reviewerExecSelftest || reviewerExecOut != "" || reviewerExecTimeout != 0 {
			return errors.New("--selftest, --out and --timeout need --sandbox")
		}
		townRoot, _ := reviewerTownRoot() // outside a town there are no configured names
		if required, err := sandboxRequired(townRoot); err != nil || required {
			reason := "review.sandbox.required is set; use --sandbox"
			if err != nil {
				reason = err.Error()
			}
			fmt.Fprintf(os.Stderr, "gt reviewer exec: %s; PR command not run\n", reason)
			cmd.SilenceUsage, cmd.SilenceErrors = true, true
			return NewSilentExit(reviewer.SandboxUnavailableExit)
		}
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

var (
	reviewerExecSandbox  bool
	reviewerExecSelftest bool
	reviewerExecTimeout  time.Duration
	reviewerExecOut      string
)

// reviewerTownRoot finds the town: the one the session was started in (the
// environment, which PR code cannot set) before any a checkout's files could
// claim by being found from the working directory.
func reviewerTownRoot() (string, error) {
	if root := sessionTownRoot(); root != "" {
		return root, nil
	}
	return workspace.FindFromCwdOrError()
}

// sessionTownRoot is the town named by the session's environment, or empty.
func sessionTownRoot() string {
	for _, name := range []string{"GT_TOWN_ROOT", "GT_ROOT"} {
		if root := os.Getenv(name); root != "" {
			if ok, _ := workspace.IsWorkspace(root); ok {
				return root
			}
		}
	}
	return ""
}

// rigSandboxSettings returns the review.sandbox settings of a rig in the town's
// registry, or none when it has none. A registry or settings file that cannot be
// read, or a rig that is not in it, is an error: what it requires is then unknown.
func rigSandboxSettings(townRoot, rigName string) (rigPath string, cfg *config.ReviewSandboxConfig, err error) {
	rigs, err := config.LoadRigsConfig(constants.MayorRigsPath(townRoot))
	if err != nil {
		return "", nil, fmt.Errorf("rig registry unreadable: %w", err)
	}
	if _, ok := rigs.Rigs[rigName]; !ok {
		return "", nil, fmt.Errorf("rig %q is not in the registry", rigName)
	}
	return loadRigSandbox(townRoot, rigName)
}

func loadRigSandbox(townRoot, rigName string) (rigPath string, cfg *config.ReviewSandboxConfig, err error) {
	rigPath, review, err := loadRigReview(townRoot, rigName)
	if review != nil {
		cfg = review.Sandbox
	}
	return rigPath, cfg, err
}

// loadRigReview returns a rig's review settings, or none when it has none.
func loadRigReview(townRoot, rigName string) (rigPath string, review *config.ReviewConfig, err error) {
	rigPath = filepath.Join(townRoot, rigName)
	settings, err := config.LoadRigSettings(config.RigSettingsPath(rigPath))
	if err != nil && !errors.Is(err, config.ErrNotFound) {
		return rigPath, nil, fmt.Errorf("rig %q settings unreadable: %w", rigName, err)
	}
	if settings != nil {
		review = settings.Review
	}
	return rigPath, review, nil
}

// sessionRig is the rig the reviewer session belongs to: GT_RIG, or the rig of
// the reviewer directory it runs in. It is empty when neither says.
func sessionRig(townRoot string) string {
	if rig := os.Getenv("GT_RIG"); rig != "" {
		return rig
	}
	if cwd, err := os.Getwd(); err == nil {
		if info := detectRole(cwd, townRoot); info.Role == RoleReviewer {
			return info.Rig
		}
	}
	return ""
}

// sandboxRequired reports whether PR code may run only in the sandbox. It is
// keyed on the session's rig, not on where the command is run or what it
// targets. With no known rig, any rig that requires it does. Whatever cannot be
// read is an error, never "not required".
func sandboxRequired(townRoot string) (bool, error) {
	if townRoot == "" {
		return false, errors.New("no town found, so the sandbox requirement is unknown")
	}
	if rig := sessionRig(townRoot); rig != "" {
		_, cfg, err := rigSandboxSettings(townRoot, rig)
		return cfg != nil && cfg.Required, err
	}
	rigs, err := config.LoadRigsConfig(constants.MayorRigsPath(townRoot))
	if err != nil {
		return false, fmt.Errorf("rig registry unreadable: %w", err)
	}
	required := false
	for name := range rigs.Rigs {
		_, cfg, err := loadRigSandbox(townRoot, name)
		if err != nil {
			return false, err
		}
		required = required || (cfg != nil && cfg.Required)
	}
	return required, nil
}

// sandboxRig finds what a sandboxed run is built from: the rig's settings and the
// checkout to mount. The checkout is the git root of the working directory, and
// must be one of the reviewer's own, under the rig's reviewer directory. A town,
// rig or settings a PR plants inside its checkout therefore never match: the
// checkout is not under the planted rig's reviewer directory.
func sandboxRig() (*config.ReviewSandboxConfig, string, string, error) {
	cwd, err := os.Getwd()
	if err != nil {
		return nil, "", "", err
	}
	townRoot, err := reviewerTownRoot()
	if err != nil {
		return nil, "", "", err
	}
	info := detectRole(cwd, townRoot)
	if info.Role != RoleReviewer || info.Rig == "" {
		return nil, "", "", errors.New("not inside the reviewer's checkout")
	}
	rigPath, cfg, err := rigSandboxSettings(townRoot, info.Rig)
	if err != nil {
		return nil, "", "", err
	}
	dir, err := filepath.EvalSymlinks(cwd)
	if err != nil {
		return nil, "", "", err
	}
	root := dir
	for ; ; root = filepath.Dir(root) {
		if _, err := os.Lstat(filepath.Join(root, ".git")); err == nil {
			break
		}
		if root == filepath.Dir(root) {
			return nil, "", "", errors.New("not inside a git checkout")
		}
	}
	if !reviewer.PathWithin(filepath.Join(rigPath, "reviewer"), root) || root == filepath.Join(rigPath, "reviewer") {
		return nil, "", "", fmt.Errorf("checkout %s is not under the rig's reviewer directory", root)
	}
	sub, err := filepath.Rel(root, dir)
	if err != nil {
		return nil, "", "", err
	}
	if sub == "." {
		sub = ""
	}
	return cfg, root, filepath.ToSlash(sub), nil
}

// runReviewerExecSandbox runs args in the rig's sandbox.
func runReviewerExecSandbox(cmd *cobra.Command, args []string) error {
	cmd.SilenceUsage, cmd.SilenceErrors = true, true
	if reviewerExecSelftest {
		args = reviewer.SandboxSelftest
	}
	sandbox, checkout, sub, err := sandboxRig()
	var unavailable *reviewer.SandboxUnavailableError
	var runErr *reviewer.SandboxRunError
	if err == nil {
		var code int
		code, err = reviewer.RunSandbox(reviewer.SandboxOptions{
			Config: sandbox, Checkout: checkout, Subdir: sub, Timeout: reviewerExecTimeout, OutDir: reviewerExecOut,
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
