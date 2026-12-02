package reviewer

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/steveyegge/gastown/internal/config"
)

// The sandbox runs a PR command in a container with no network, as another user,
// seeing only a read-only copy of the checkout, the Go module cache and scratch
// space. Every docker flag and mount is built here from the rig's settings.

// SandboxUnavailableExit is the exit code when the sandbox could not be used.
const SandboxUnavailableExit = 111

// SandboxUnavailableError reports a failed precondition: the command did not run.
type SandboxUnavailableError struct{ Reason string }

func (e *SandboxUnavailableError) Error() string {
	return "sandbox unavailable (" + e.Reason + ")"
}

// SandboxRunError reports a run whose outcome is unknown: the docker client
// failed after the container may have started, so the command may have run.
type SandboxRunError struct{ Err error }

func (e *SandboxRunError) Error() string { return "docker client failed: " + e.Err.Error() }

func unavailable(format string, args ...any) error {
	return &SandboxUnavailableError{Reason: fmt.Sprintf(format, args...)}
}

const (
	sandboxUser     = "65532:65532" // nobody-like, not the reviewer's uid
	sandboxOutCap   = 64 << 20      // bytes a run may leave in --out
	outputHeadLimit = 512 << 10     // bytes of each stream passed through live
	outputTailLimit = 512 << 10     // bytes of each stream kept after that
	tmpfsOpts       = "rw,exec,nosuid,size=%s,uid=65532,gid=65532"
)

// daemonTimeout bounds the check that the docker daemon answers.
var daemonTimeout = 5 * time.Second

var (
	digestPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	cpusPattern   = regexp.MustCompile(`^[0-9]+(\.[0-9]+)?$`)
	memoryPattern = regexp.MustCompile(`^[0-9]+[kmg]?$`)
	// A bind mount source is joined to its target with ":" and options with ",".
	mountUnsafe = regexp.MustCompile(`[:,\x00-\x1f]`)
)

// sandboxScript is the container's main process, so its exit code is its own and
// the command cannot forge one. $1 is the seconds after which the command is
// killed from inside, even if gt is gone, and $2 the directory of /work to run in. A failed setup exits 111. The command's
// own 111 and 125-127 read as 1, so on the host those codes mean it never ran.
const sandboxScript = `t=$1; d=$2; shift 2
{ cp -R /src/. /work/ && rm -rf /work/.git && cd "/work/$d"; } || exit 111
[ ! -d /gocache-seed ] || cp -R /gocache-seed/. /gocache/ 2>/dev/null
timeout -s KILL "$t" "$@"; rc=$?
[ ! -d /out ] || chmod -R a+rwX /out 2>/dev/null
case $rc in 111|125|126|127) echo "gt: the command exited $rc; reported as 1" >&2; rc=1 ;; esac
exit $rc`

// SandboxOptions are the inputs of one sandboxed run.
type SandboxOptions struct {
	Config   *config.ReviewSandboxConfig
	Checkout string        // the PR checkout root; its tracked files are copied in, read-only
	Subdir   string        // where in the checkout to run, "" for its root
	Timeout  time.Duration // 0 takes the setting, then the default
	OutDir   string        // optional host directory for results
}

// dockerEnv is enough environment to find the daemon, and no secrets.
func dockerEnv() []string {
	var env []string
	for _, name := range []string{"PATH", "HOME", "USER", "TMPDIR", "DOCKER_HOST", "DOCKER_CONTEXT", "DOCKER_CONFIG", "XDG_RUNTIME_DIR"} {
		if v, ok := os.LookupEnv(name); ok {
			env = append(env, name+"="+v)
		}
	}
	return env
}

func docker(ctx context.Context, bin string, args ...string) ([]byte, error) {
	c := exec.CommandContext(ctx, bin, args...) //nolint:gosec // bin is checked in preflight
	c.Env, c.WaitDelay = dockerEnv(), 2*time.Second
	return c.Output()
}

// trustedPath resolves path and returns its file info, which must belong to the
// current user (or root, if rootOK) and not be writable by group or others.
func trustedPath(path string, rootOK bool) (os.FileInfo, error) {
	if !filepath.IsAbs(path) {
		return nil, fmt.Errorf("%q is not an absolute path", path)
	}
	info, err := os.Stat(path) // follows symlinks
	if err != nil {
		return nil, err
	}
	if !ownedByCurrentUser(info) && !(rootOK && ownedByRootOrCurrentUser(info)) {
		return nil, fmt.Errorf("%q is owned by another user", path)
	}
	if info.Mode().Perm()&0o022 != 0 {
		return nil, fmt.Errorf("%q is writable by others", path)
	}
	return info, nil
}

// PathWithin reports whether path, once symlinks are resolved, is root or below
// it. A path that cannot be resolved is not within.
func PathWithin(root, path string) bool {
	r, err1 := filepath.EvalSymlinks(root)
	p, err2 := filepath.EvalSymlinks(path)
	if err1 != nil || err2 != nil {
		return false
	}
	rel, err := filepath.Rel(r, p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func sandboxLimits(cfg *config.ReviewSandboxConfig) (cpus, memory, pids string, err error) {
	cpus, memory, pids = cmp.Or(cfg.CPUs, config.DefaultSandboxCPUs), cmp.Or(cfg.Memory, config.DefaultSandboxMemory),
		strconv.Itoa(cmp.Or(cfg.PidsLimit, config.DefaultSandboxPidsLimit))
	if !cpusPattern.MatchString(cpus) || !memoryPattern.MatchString(memory) {
		return "", "", "", unavailable("invalid cpu or memory limit")
	}
	return cpus, memory, pids, nil
}

// sandboxPreflight checks what a run depends on; nothing the host runs or mounts
// may come from inside the checkout.
func sandboxPreflight(cfg *config.ReviewSandboxConfig, checkout, outDir string) (bin, src string, err error) {
	if cfg == nil {
		return "", "", unavailable("rig has no review.sandbox settings")
	}
	if cfg.Profile != "go" {
		return "", "", unavailable("rig has no sandbox profile for %q", cfg.Profile)
	}
	if info, err := trustedPath(cfg.Docker, true); err != nil || !info.Mode().IsRegular() {
		return "", "", unavailable("docker binary %q is not a trusted executable: %v", cfg.Docker, err)
	}
	for name, dir := range map[string]string{"module cache": cfg.ModCache, "build cache": cfg.BuildCache} {
		if info, err := trustedPath(dir, false); err != nil || !info.IsDir() || mountUnsafe.MatchString(dir) {
			return "", "", unavailable("%s %q is not a trusted directory: %v", name, dir, err)
		}
	}
	if outDir != "" {
		if info, err := os.Stat(outDir); err != nil || !info.IsDir() || !filepath.IsAbs(outDir) || mountUnsafe.MatchString(outDir) {
			return "", "", unavailable("output directory %q is not usable", outDir)
		}
	}
	if src, err = filepath.EvalSymlinks(checkout); err != nil || !filepath.IsAbs(src) || mountUnsafe.MatchString(src) {
		return "", "", unavailable("checkout %q cannot be mounted", checkout)
	}
	for _, p := range []string{cfg.Docker, cfg.ModCache, cfg.BuildCache} {
		if PathWithin(src, p) {
			return "", "", unavailable("%q is inside the checkout", p)
		}
	}
	if _, _, _, err := sandboxLimits(cfg); err != nil {
		return "", "", err
	}
	if !digestPattern.MatchString(cfg.ImageDigest) || cfg.Image == "" {
		return "", "", unavailable("image and image_digest are not both set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), daemonTimeout)
	defer cancel()
	if _, err := docker(ctx, cfg.Docker, "version", "--format", "{{.Server.Version}}"); err != nil {
		return "", "", unavailable("docker daemon did not answer within %s", daemonTimeout)
	}
	id, err := docker(ctx, cfg.Docker, "image", "inspect", "--format", "{{.Id}}", cfg.ImageDigest)
	if err != nil || strings.TrimSpace(string(id)) != cfg.ImageDigest {
		return "", "", unavailable("image %s with digest %s is not present locally", cfg.Image, cfg.ImageDigest)
	}
	return cfg.Docker, src, nil
}

// sandboxArgv returns the arguments of "docker run" for command. Only the
// settings, the resolved checkout, the output directory and the container name
// reach a flag or a mount; command follows the image and is only arguments.
func sandboxArgv(cfg *config.ReviewSandboxConfig, name, checkout, outDir string, command []string) []string {
	cpus, memory, pids, _ := sandboxLimits(cfg)
	tmpfs := func(path, size string) []string {
		return []string{"--tmpfs", path + ":" + fmt.Sprintf(tmpfsOpts, size)}
	}
	args := []string{
		"run", "--rm", "--name", name, "--pull=never", "--network", "none", "--read-only",
		"--cap-drop", "ALL", "--security-opt", "no-new-privileges", "--user", sandboxUser,
		"--pids-limit", pids, "--memory", memory, "--memory-swap", memory, "--cpus", cpus,
		"--workdir", "/work",
		"-v", checkout + ":/src:ro",
		"-v", cfg.ModCache + ":/gomod:ro",
		"-v", cfg.BuildCache + ":/gocache-seed:ro",
	}
	for _, t := range [][2]string{{"/work", "1g"}, {"/gocache", "2g"}, {"/tmp", "512m"}, {"/home/runner", "64m"}} {
		args = append(args, tmpfs(t[0], t[1])...)
	}
	if outDir != "" {
		args = append(args, "-v", outDir+":/out")
	}
	for _, e := range []string{
		"CI=1", "GOFLAGS=-mod=mod -buildvcs=false", "GOPROXY=off", "GOTOOLCHAIN=local", "TZ=UTC", "LANG=C.UTF-8",
		"HOME=/home/runner", "TMPDIR=/tmp", "GOPATH=/tmp/gopath", "GOMODCACHE=/gomod", "GOCACHE=/gocache",
	} {
		args = append(args, "-e", e)
	}
	args = append(args, "--entrypoint", "/bin/sh", cfg.ImageDigest, "-c", sandboxScript, "sh")
	return append(args, command...) // the first element is the in-container timeout
}

// stageTracked copies the checkout's tracked files into a new directory of ours,
// readable by the container's user, and returns it. Untracked and ignored files
// (caches, indexes, settings, built binaries) never reach the container, and the
// file modes are reset so a 0600 file cannot break the container's copy.
func stageTracked(checkout string) (stage string, err error) {
	git := exec.Command("git", "--no-optional-locks", "-c", "core.fsmonitor=false", "-C", checkout, "ls-files", "-z") //nolint:gosec // fixed arguments
	git.Env = []string{"PATH=" + os.Getenv("PATH"), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull}
	list, err := git.Output()
	if err != nil {
		return "", fmt.Errorf("git ls-files: %w", err)
	}
	if stage, err = os.MkdirTemp("", "gt-sandbox-src-"); err != nil {
		return "", err
	}
	defer func() {
		if err != nil {
			_ = os.RemoveAll(stage)
		}
	}()
	if mountUnsafe.MatchString(stage) {
		return "", fmt.Errorf("%q cannot be mounted", stage)
	}
	if err = os.Chmod(stage, 0o755); err != nil { //nolint:gosec // the container's user must read it
		return "", err
	}
	for _, rel := range strings.Split(strings.TrimSuffix(string(list), "\x00"), "\x00") {
		if rel == "" {
			continue
		}
		if !filepath.IsLocal(rel) {
			return "", fmt.Errorf("tracked path %q is outside the checkout", rel)
		}
		src, dst := filepath.Join(checkout, rel), filepath.Join(stage, rel)
		info, lerr := os.Lstat(src)
		if lerr != nil || !(info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0) {
			continue // deleted, or a submodule's directory
		}
		if !PathWithin(checkout, filepath.Dir(src)) {
			return "", fmt.Errorf("tracked path %q is reached through a link out of the checkout", rel)
		}
		if err = os.MkdirAll(filepath.Dir(dst), 0o755); err != nil { //nolint:gosec // the container's user must read it
			return "", err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			target, rerr := os.Readlink(src)
			if rerr == nil {
				rerr = os.Symlink(target, dst)
			}
			if rerr != nil {
				return "", rerr
			}
			continue
		}
		data, rerr := os.ReadFile(src) //nolint:gosec // a tracked file of the checkout
		mode := os.FileMode(0o644)
		if info.Mode()&0o111 != 0 {
			mode = 0o755
		}
		if rerr != nil {
			return "", rerr
		}
		if err = os.WriteFile(dst, data, mode); err != nil { //nolint:gosec // see above
			return "", err
		}
	}
	return stage, nil
}

// killGrace is how long a stopped run may take to end after its container is
// removed before the docker client is killed.
var killGrace = 5 * time.Second

// RunSandbox runs command in the sandbox and returns its exit code. A
// *SandboxUnavailableError means the command was not run: a failed
// precondition, a docker failure (exit 125-127) or a failed setup (exit 111).
// The command's own 111 and 125-127 come back as 1. A run over its timeout
// returns 124. A *SandboxRunError means the outcome is unknown.
func RunSandbox(opts SandboxOptions, command []string, stdout, stderr io.Writer) (int, error) {
	bin, checkout, err := sandboxPreflight(opts.Config, opts.Checkout, opts.OutDir)
	if err != nil {
		return 0, err
	}
	timeout := opts.Timeout
	if timeout == 0 {
		timeout = config.DefaultSandboxTimeout
		if d, err := time.ParseDuration(opts.Config.Timeout); err == nil && d > 0 {
			timeout = d
		}
	}
	var suffix [6]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return 0, unavailable("no random name: %v", err)
	}
	name := "gt-pr-sandbox-" + hex.EncodeToString(suffix[:])
	staged, err := stageTracked(checkout)
	if err != nil {
		return 0, unavailable("cannot stage the checkout's tracked files: %v", err)
	}
	defer os.RemoveAll(staged)
	checkout = staged
	runOut := ""
	if opts.OutDir != "" {
		// The container's user is not ours, so only this fresh directory is open.
		runOut = filepath.Join(opts.OutDir, name)
		if err := os.Mkdir(runOut, 0o700); err != nil || os.Chmod(runOut, 0o777) != nil { //nolint:gosec // for the container's user
			return 0, unavailable("cannot make the output directory: %v", err)
		}
		defer finishOut(runOut, stderr)
	}

	// The container kills the command itself a little after our own timeout.
	command = append([]string{strconv.Itoa(int(timeout.Seconds()) + 10), opts.Subdir}, command...)

	remove := func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, _ = docker(ctx, bin, "rm", "-f", name)
	}
	defer remove()

	head, tail := &tailWriter{w: stdout}, &tailWriter{w: stderr}
	c := exec.Command(bin, sandboxArgv(opts.Config, name, checkout, runOut, command)...) //nolint:gosec // see sandboxPreflight
	c.Env, c.Stdout, c.Stderr, c.WaitDelay = dockerEnv(), head, tail, 10*time.Second
	defer head.flush()
	defer tail.flush()

	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(signals)
	if err := c.Start(); err != nil {
		return 0, unavailable("docker did not start: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- c.Wait() }()
	timer := time.NewTimer(timeout)
	defer timer.Stop()

	var stopped int // the exit code to report when we ended the run
	var grace <-chan time.Time
	stop := func(code int) {
		stopped = code
		remove()
		grace = time.After(killGrace)
	}
	kill := func() (int, error) {
		_ = c.Process.Kill()
		select { // the copying of output ends with the process
		case <-done:
		case <-time.After(c.WaitDelay + time.Second):
		}
		return stopped, nil
	}
	for {
		select {
		case sig := <-signals:
			if stopped != 0 {
				return kill()
			}
			stop(128 + int(sig.(syscall.Signal)))
		case <-timer.C:
			fmt.Fprintf(tail, "gt reviewer exec: sandbox timed out after %s\n", timeout)
			stop(124)
		case <-grace:
			return kill()
		case err := <-done:
			var exit *exec.ExitError
			code := 0
			switch {
			case stopped != 0:
				return stopped, nil
			case errors.As(err, &exit):
				code = max(exit.ExitCode(), 1) // killed by a signal reads -1
			case errors.Is(err, exec.ErrWaitDelay):
				code = c.ProcessState.ExitCode()
			case err != nil:
				return 0, &SandboxRunError{Err: err}
			}
			switch code {
			case 111, 125, 126, 127:
				return 0, unavailable("docker or the container setup failed (exit %d)", code)
			}
			return code, nil
		}
	}
}

// finishOut reports where the run's files are, or removes them when they are
// over the cap: a bind mount cannot be limited, so the limit is applied after.
func finishOut(dir string, stderr io.Writer) {
	var total int64
	_ = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if info, ierr := d.Info(); err == nil && ierr == nil {
			total += info.Size()
		}
		return nil
	})
	_ = os.Chmod(dir, 0o700)
	if total > sandboxOutCap {
		if err := os.RemoveAll(dir); err != nil {
			fmt.Fprintf(stderr, "gt reviewer exec: output over %d MiB; could not remove %s: %v\n", sandboxOutCap>>20, dir, err)
			return
		}
		fmt.Fprintf(stderr, "gt reviewer exec: output over %d MiB discarded\n", sandboxOutCap>>20)
		return
	}
	fmt.Fprintf(stderr, "gt reviewer exec: output files in %s\n", dir)
}

// tailWriter passes the first outputHeadLimit bytes through as they arrive, then
// holds the last outputTailLimit bytes of the rest for flush, so a long run
// ends with its own last lines.
type tailWriter struct {
	mu      sync.Mutex // the docker client's copying and our own notices both write
	w       io.Writer
	passed  int
	tail    []byte
	dropped int
}

func (t *tailWriter) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	n := len(p)
	if t.passed < outputHeadLimit {
		k := min(len(p), outputHeadLimit-t.passed)
		_, _ = t.w.Write(p[:k]) // a closed reader must not stop the run
		t.passed, p = t.passed+k, p[k:]
	}
	t.tail = append(t.tail, p...)
	if over := len(t.tail) - outputTailLimit; over > 0 {
		t.tail, t.dropped = slices.Clone(t.tail[over:]), t.dropped+over
	}
	return n, nil
}

func (t *tailWriter) flush() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.dropped > 0 {
		fmt.Fprintf(t.w, "\n[gt: %d bytes of output omitted]\n", t.dropped)
	}
	_, _ = t.w.Write(t.tail)
	t.tail, t.dropped = nil, 0
}
