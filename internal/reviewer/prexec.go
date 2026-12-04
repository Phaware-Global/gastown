package reviewer

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/steveyegge/gastown/internal/config"
	"github.com/steveyegge/gastown/internal/doltport"
)

// Code from a pull request (its tests, its build scripts) runs through
// RunPRCommand, not in the reviewer's own environment. That environment holds
// the reviewer's GitHub token and other secrets, and leads to the town's tmux
// and Dolt servers. This guards against accidents and casual reads, not against
// hostile code: it runs as the same user, so it can still read credentials by
// absolute path or from the OS keychain, read other processes' environments,
// and reach the town's socket or Dolt port by name.

// prEnvNames are the only variables, besides the LC_ locale ones, that a PR
// command inherits: what builds and tests need.
var prEnvNames = []string{
	"PATH", "LANG", "LANGUAGE", "TZ", "TERM", "USER", "LOGNAME", "SHELL", "TMPDIR", "CI",
	"GOPATH", "GOCACHE", "GOMODCACHE", "GOROOT", "GOFLAGS", "GOTOOLCHAIN", "GOPROXY", "GOSUMDB", "GOMAXPROCS",
	"GOPRIVATE", "GONOPROXY", "GONOSUMDB", "GOINSECURE",
	"CC", "CXX", "CGO_ENABLED", "CGO_CFLAGS", "CGO_CPPFLAGS", "CGO_CXXFLAGS", "CGO_LDFLAGS",
	"PKG_CONFIG_PATH", "SDKROOT", "DEVELOPER_DIR",
	// Windows
	"SYSTEMROOT", "SYSTEMDRIVE", "WINDIR", "COMSPEC", "PATHEXT", "TEMP", "TMP",
}

// goEnvNames are the Go settings that default to places under HOME or may be
// stored there by "go env -w", so a private HOME would lose them.
var goEnvNames = []string{
	"GOPATH", "GOCACHE", "GOMODCACHE", "CGO_CFLAGS", "CGO_CPPFLAGS", "CGO_CXXFLAGS", "CGO_LDFLAGS",
	"GOPRIVATE", "GONOPROXY", "GONOSUMDB", "GOINSECURE",
}

// urlCredentials matches a user or password in a URL, as a proxy setting may
// carry.
var urlCredentials = regexp.MustCompile(`://[^/\s]*@`)

// CheckoutEnv tells a PR command where the checkout is, since it does not start
// there.
const CheckoutEnv = "GT_PR_CHECKOUT"

// deadDoltPort replaces the Dolt port. Unsetting it is not enough: without a
// port, gt and bd fall back to the production server's.
const deadDoltPort = "1"

// allowedEnv returns the part of environ that a PR command may inherit: the
// prEnvNames, less anything secret by name or carrying credentials in a URL.
func allowedEnv(environ, configured []string) []string {
	var env []string
	for _, entry := range environ {
		name, value, _ := strings.Cut(entry, "=")
		key := name
		if runtime.GOOS == "windows" {
			key = strings.ToUpper(name) // names there ignore case
		}
		allowed := slices.Contains(prEnvNames, key) || strings.HasPrefix(key, "LC_")
		if allowed && !config.IsSecretEnvName(name, configured) && !urlCredentials.MatchString(value) {
			env = append(env, entry)
		}
	}
	return env
}

// prCommandEnv returns the environment of a PR command: the allowed part of
// environ, less anything secret by name (see config.IsSecretEnvName, given
// configured), with HOME, gh's configuration, the working directory and tmux in
// privateDir, and Dolt at a port nothing listens on.
func prCommandEnv(environ, configured []string, privateDir, checkout string) []string {
	env := allowedEnv(environ, configured)
	home := filepath.Join(privateDir, privateHome)
	return append(env,
		"HOME="+home,
		"USERPROFILE="+home,
		"XDG_CONFIG_HOME="+filepath.Join(home, ".config"),
		"GH_CONFIG_DIR="+filepath.Join(privateDir, privateGHConfig),
		// The system's git configuration may name a credential helper.
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0",
		"PWD="+privateDir,
		CheckoutEnv+"="+checkout,
		"TMUX_TMPDIR="+privateDir,
		// gt prefers a town's configured port to GT_DOLT_PORT, so it needs
		// the forcing variable. bd reads its own two.
		doltport.ForceEnv+"="+deadDoltPort,
		"GT_DOLT_PORT="+deadDoltPort,
		"BEADS_DOLT_PORT="+deadDoltPort,
		"BEADS_DOLT_SERVER_PORT="+deadDoltPort,
		// bd would otherwise start a server of its own on finding none.
		"BEADS_DOLT_AUTO_START=0",
	)
}

// withGoEnv returns environ with goEnvNames set to what go uses now, and the
// toolchain in use first on PATH: a version manager's "go" shim finds it through
// HOME. Without a working go there is nothing to preserve.
//
// go runs with the scrubbed environment, not environ: the caller's GOTOOLCHAIN,
// GOPROXY or GOENV must not make it fetch and run a toolchain with the caller's
// secrets in its environment. Only the variables that tell it where its
// settings file is, and GOTOOLCHAIN=local, are added.
func withGoEnv(environ, configured []string, dir string) []string {
	args := append([]string{"env", "-json", "GOROOT"}, goEnvNames...)
	c := exec.Command("go", args...) //nolint:gosec // fixed arguments
	c.Dir, c.Env = dir, goProbeEnv(environ, configured)
	out, err := c.Output()
	var values map[string]string
	if err != nil || json.Unmarshal(out, &values) != nil {
		return environ
	}
	env := slices.Clone(environ)
	for _, name := range goEnvNames {
		if values[name] != "" {
			env = append(env, name+"="+values[name])
		}
	}
	if root := values["GOROOT"]; root != "" {
		for _, entry := range environ {
			name, path, _ := strings.Cut(entry, "=")
			if strings.EqualFold(name, "PATH") { // "Path" on Windows
				env = append(env, name+"="+filepath.Join(root, "bin")+string(os.PathListSeparator)+path)
			}
		}
	}
	return env
}

// nodePrograms are the commands that need the node toolchain.
var nodePrograms = []string{"node", "npm", "npx", "pnpm", "yarn", "corepack"}

// withNodeEnv returns environ with the directory of the node in use first on
// PATH, where npm, npx and corepack's package managers sit: a version manager's
// shims find them through HOME. COREPACK_HOME keeps the package managers that
// corepack has already downloaded. node is asked as go is in withGoEnv, with
// the scrubbed environment and outside the checkout, so a checkout's version
// pin is not followed. Without a working node there is nothing to preserve.
func withNodeEnv(environ, configured []string, dir string) []string {
	var path, home, cache, corepack string
	for _, entry := range environ {
		name, value, _ := strings.Cut(entry, "=")
		switch {
		case name == "PATH" || runtime.GOOS == "windows" && strings.EqualFold(name, "PATH"):
			path = value // the last entry wins
		case name == "HOME":
			home = value
		case name == "XDG_CACHE_HOME":
			cache = value
		case name == "COREPACK_HOME":
			corepack = value
		}
	}
	env := slices.Clone(environ)
	if cache == "" && home != "" {
		cache = filepath.Join(home, ".cache")
	}
	if corepack == "" && cache != "" {
		corepack = filepath.Join(cache, "node", "corepack")
	}
	if info, err := os.Stat(corepack); err == nil && info.IsDir() {
		env = append(env, "COREPACK_HOME="+corepack)
	}

	probe := goProbeEnv(environ, configured)
	node, err := programPath("node", probe, dir)
	if err != nil {
		return env
	}
	c := exec.Command(node, "-p", "process.execPath") //nolint:gosec // fixed arguments
	c.Dir, c.Env = dir, probe
	c.WaitDelay = 10 * time.Second
	out, err := c.Output()
	real := strings.TrimSpace(string(out))
	if err != nil || !filepath.IsAbs(real) {
		return env
	}
	return append(env, "PATH="+filepath.Dir(real)+string(os.PathListSeparator)+path)
}

// goProbeEnv is the environment that "go env" runs in.
func goProbeEnv(environ, configured []string) []string {
	var env []string
	for _, entry := range allowedEnv(environ, configured) {
		// Neither is needed to report settings, and a proxy is where a fetch goes.
		if name, _, _ := strings.Cut(entry, "="); name != "GOTOOLCHAIN" && name != "GOPROXY" {
			env = append(env, entry)
		}
	}
	for _, entry := range environ {
		name, _, _ := strings.Cut(entry, "=")
		if slices.Contains([]string{"HOME", "USERPROFILE", "APPDATA", "XDG_CONFIG_HOME"}, name) {
			env = append(env, entry)
		}
	}
	return append(env, "GOTOOLCHAIN=local")
}

// programPath returns the file to run for name. A bare name is looked up on the
// PATH of env, the command's environment, since gt's own may lead to a version
// manager's shim that fails under a private HOME. A relative path is one in the
// checkout.
func programPath(name string, env []string, checkout string) (string, error) {
	if filepath.IsAbs(name) {
		return name, nil
	}
	if filepath.Base(name) != name {
		return filepath.Join(checkout, name), nil
	}
	var path string
	for _, entry := range env {
		key, value, _ := strings.Cut(entry, "=")
		if key == "PATH" || runtime.GOOS == "windows" && strings.EqualFold(key, "PATH") {
			path = value // the last entry wins, as in os/exec
		}
	}
	for _, dir := range filepath.SplitList(path) {
		if !filepath.IsAbs(dir) {
			continue // it would be searched from the wrong directory
		}
		if found, err := exec.LookPath(filepath.Join(dir, name)); err == nil {
			return found, nil
		}
	}
	return "", &exec.Error{Name: name, Err: exec.ErrNotFound}
}

// The directories under the private one that stand in for HOME and gh's
// configuration. Both start empty.
const (
	privateHome     = "home"
	privateGHConfig = "gh"
)

// RunPRCommand runs argv with the environment of prCommandEnv, in a private
// temporary directory outside the town, so that nothing found from the working
// directory (a workspace, a .beads redirect) leads back to it. The directory is
// removed afterwards, along with any tmux server started in it. It returns the
// command's exit code; err reports a command that did not run.
func RunPRCommand(argv, configured []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	return RunPRCommandWithEnv(argv, configured, nil, stdin, stdout, stderr)
}

// RunPRCommandWithEnv is RunPRCommand with extra NAME=value entries added to the
// command's environment, and to the "go env" probe's. The caller vets the names:
// they are not scrubbed.
func RunPRCommandWithEnv(argv, configured, extra []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	checkout, err := os.Getwd()
	if err != nil {
		return 0, fmt.Errorf("finding the checkout: %w", err)
	}
	base := "/tmp" // socket paths are length-limited, and os.TempDir is long on macOS
	if runtime.GOOS == "windows" {
		base = ""
	}
	privateDir, err := os.MkdirTemp(base, "gt-pr-")
	if err != nil {
		return 0, fmt.Errorf("making a private directory: %w", err)
	}
	defer removeTmuxDir(privateDir)
	for _, name := range []string{privateHome, privateGHConfig} {
		if err := os.Mkdir(filepath.Join(privateDir, name), 0o700); err != nil {
			return 0, fmt.Errorf("making a private directory: %w", err)
		}
	}

	environ := withGoEnv(append(os.Environ(), extra...), configured, privateDir)
	var corepack []string
	if slices.Contains(nodePrograms, argv[0]) {
		environ = withNodeEnv(environ, configured, privateDir)
		for _, entry := range environ {
			if strings.HasPrefix(entry, "COREPACK_HOME=") {
				corepack = []string{entry} // not in prEnvNames, so carried over here
			}
		}
	}
	env := prCommandEnv(environ, configured, privateDir, checkout)
	env = append(append(env, corepack...), extra...)
	program, err := programPath(argv[0], env, checkout)
	if err != nil {
		return 0, err
	}
	c := exec.Command(program, argv[1:]...) //nolint:gosec // the caller's command
	c.Args[0] = argv[0]                     // some programs act on the name they are run by
	c.Dir, c.Env = privateDir, env
	c.Stdin, c.Stdout, c.Stderr = stdin, stdout, stderr
	// A background process the command leaves behind must not hold us open.
	c.WaitDelay = 10 * time.Second

	// Signals are passed on, so that the directory is still removed.
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(signals)

	if err := c.Start(); err != nil {
		return 0, err
	}
	done := make(chan error, 1)
	go func() { done <- c.Wait() }()
	for {
		select {
		case sig := <-signals:
			_ = c.Process.Signal(sig)
		case err := <-done:
			var exit *exec.ExitError
			switch {
			case errors.As(err, &exit):
				if code := exit.ExitCode(); code >= 0 {
					return code, nil
				}
				return 1, nil // killed by a signal
			case errors.Is(err, exec.ErrWaitDelay):
				return c.ProcessState.ExitCode(), nil
			}
			return 0, err
		}
	}
}

// removeTmuxDir stops the tmux servers whose sockets are under dir, then
// removes it.
func removeTmuxDir(dir string) {
	matches, _ := filepath.Glob(filepath.Join(dir, "tmux-*", "*"))
	for _, socket := range matches {
		// The PR command could write here, so a link, even to a directory on
		// the way, may lead to the town's server.
		if ownedAs(dir, os.ModeDir) && ownedAs(filepath.Dir(socket), os.ModeDir) && ownedAs(socket, os.ModeSocket) {
			_ = exec.Command("tmux", "-S", socket, "kill-server").Run() //nolint:gosec // a socket under our own directory
		}
	}
	_ = os.RemoveAll(dir)
}

// ownedAs reports whether path itself, not what it links to, is of the given
// type and belongs to the current user.
func ownedAs(path string, kind os.FileMode) bool {
	info, err := os.Lstat(path)
	return err == nil && info.Mode().Type() == kind && ownedByCurrentUser(info)
}
