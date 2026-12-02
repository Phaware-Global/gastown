package reviewer

import (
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
	"syscall"
	"time"

	"github.com/steveyegge/gastown/internal/config"
)

// RunSandbox runs a PR command in a container with no network, where PR code
// sees only a read-only copy of the checkout, the Go module cache and scratch
// space. Unlike RunPRCommand it is not the reviewer's own user: it cannot read
// the reviewer's files, keychain or sockets. Every docker flag and mount is
// built here from the rig's settings; nothing comes from the command or the
// checkout. When any precondition fails nothing is started, and the command is
// not run some other way.

// SandboxUnavailableExit is the exit code when the sandbox could not be used.
const SandboxUnavailableExit = 111

// SandboxUnavailableError reports a failed precondition: the command did not run.
type SandboxUnavailableError struct{ Reason string }

func (e *SandboxUnavailableError) Error() string {
	return "sandbox unavailable (" + e.Reason + ")"
}

func unavailable(format string, args ...any) error {
	return &SandboxUnavailableError{Reason: fmt.Sprintf(format, args...)}
}

const (
	sandboxUser     = "65532:65532" // nobody-like, not the reviewer's uid
	sandboxOutCap   = 64 << 20      // bytes a run may leave in --out
	outputHeadLimit = 512 << 10     // bytes of each stream passed through live
	outputTailLimit = 512 << 10     // bytes of each stream kept after that
	// Scratch space is memory, counted against the container's limit.
	tmpfsOpts = "rw,exec,nosuid,size=%s,uid=65532,gid=65532"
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

// sandboxScript copies the checkout into the writable work directory (without
// its .git), seeds the build cache, and runs the command given as arguments.
const sandboxScript = `cp -R /src/. /work/ && rm -rf /work/.git && ` +
	`{ [ ! -d /gocache-seed ] || cp -R /gocache-seed/. /gocache/ 2>/dev/null || true; } && ` +
	`cd /work && exec "$@"`

// SandboxSelftest is a command that checks, from inside the sandbox, that it is
// closed. It exits 0 when it is.
var SandboxSelftest = []string{"sh", "-c", `f=0
[ "$(tail -n +2 /proc/net/route | wc -l)" = 0 ] || { echo "selftest: FAIL the container has an IPv4 route"; f=1; }
( : > /etc/gt-selftest ) 2>/dev/null && { echo "selftest: FAIL root filesystem writable"; f=1; }
( : > /src/gt-selftest ) 2>/dev/null && { echo "selftest: FAIL checkout writable"; f=1; }
[ -z "$(env | grep -i -E 'token|secret|password|ssh_auth')" ] || { echo "selftest: FAIL secret-like variable"; f=1; }
[ "$(id -u)" = 65532 ] || { echo "selftest: FAIL running as uid $(id -u)"; f=1; }
[ ! -e /var/run/docker.sock ] || { echo "selftest: FAIL docker socket present"; f=1; }
[ "$f" = 0 ] && echo "selftest: ok"
exit $f`}

// SandboxOptions are the inputs of one sandboxed run.
type SandboxOptions struct {
	Config   *config.ReviewSandboxConfig
	Checkout string        // the PR checkout, mounted read-only
	Timeout  time.Duration // 0 takes the setting, then the default
	OutDir   string        // optional host directory for results
}

// dockerEnv is the environment of docker itself: enough to find its daemon, and
// none of the reviewer's secrets.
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
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(real)
	if err != nil {
		return nil, err
	}
	owned := ownedByCurrentUser(info) || rootOK && ownedByRootOrCurrentUser(info)
	if !owned {
		return nil, fmt.Errorf("%q is owned by another user", path)
	}
	if info.Mode().Perm()&0o022 != 0 {
		return nil, fmt.Errorf("%q is writable by others", path)
	}
	return info, nil
}

func sandboxLimits(cfg *config.ReviewSandboxConfig) (cpus, memory, pids string, err error) {
	cpus, memory, pids = cfg.CPUs, cfg.Memory, strconv.Itoa(cfg.PidsLimit)
	if cpus == "" {
		cpus = config.DefaultSandboxCPUs
	}
	if memory == "" {
		memory = config.DefaultSandboxMemory
	}
	if cfg.PidsLimit == 0 {
		pids = strconv.Itoa(config.DefaultSandboxPidsLimit)
	}
	if !cpusPattern.MatchString(cpus) || !memoryPattern.MatchString(memory) {
		return "", "", "", unavailable("invalid cpu or memory limit")
	}
	return cpus, memory, pids, nil
}

// sandboxPreflight checks everything a run depends on, and returns the docker
// binary and the resolved checkout to use.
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
		if info, err := trustedPath(dir, false); err != nil || !info.IsDir() {
			return "", "", unavailable("%s %q is not a trusted directory: %v", name, dir, err)
		}
	}
	if outDir != "" {
		if info, err := os.Stat(outDir); err != nil || !info.IsDir() || !filepath.IsAbs(outDir) || mountUnsafe.MatchString(outDir) {
			return "", "", unavailable("output directory %q is not usable", outDir)
		}
	}
	for _, dir := range []string{cfg.ModCache, cfg.BuildCache} {
		if mountUnsafe.MatchString(dir) {
			return "", "", unavailable("cache path %q cannot be mounted", dir)
		}
	}
	if src, err = filepath.EvalSymlinks(checkout); err != nil || !filepath.IsAbs(src) || mountUnsafe.MatchString(src) {
		return "", "", unavailable("checkout %q cannot be mounted", checkout)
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
	return append(args, command...)
}

// RunSandbox runs command in the sandbox and returns its exit code. A
// *SandboxUnavailableError means nothing was started. A run over its timeout
// returns 124.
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
	runOut := ""
	if opts.OutDir != "" {
		// The container's user is not ours, so only this fresh directory is open.
		runOut = filepath.Join(opts.OutDir, name)
		if err := os.Mkdir(runOut, 0o700); err != nil || os.Chmod(runOut, 0o777) != nil { //nolint:gosec // for the container's user
			return 0, unavailable("cannot make the output directory: %v", err)
		}
		defer finishOut(runOut, stderr)
	}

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
	for {
		select {
		case sig := <-signals:
			stopped = 128 + int(sig.(syscall.Signal))
			remove()
		case <-timer.C:
			fmt.Fprintf(stderr, "gt reviewer exec: sandbox timed out after %s\n", timeout)
			stopped = 124
			remove()
		case err := <-done:
			var exit *exec.ExitError
			switch {
			case stopped != 0:
				return stopped, nil
			case errors.As(err, &exit):
				return max(exit.ExitCode(), 1), nil // killed by a signal reads -1
			case errors.Is(err, exec.ErrWaitDelay):
				return c.ProcessState.ExitCode(), nil
			}
			return 0, err
		}
	}
}

// finishOut reports where the run's files are, or removes them when they are
// over the cap: a bind mount cannot be limited, so the limit is applied after.
func finishOut(dir string, stderr io.Writer) {
	var total int64
	_ = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if info, ierr := d.Info(); ierr == nil {
			total += info.Size()
		}
		return nil
	})
	_ = os.Chmod(dir, 0o700)
	if total > sandboxOutCap {
		_ = os.RemoveAll(dir)
		fmt.Fprintf(stderr, "gt reviewer exec: output over %d MiB discarded\n", sandboxOutCap>>20)
		return
	}
	fmt.Fprintf(stderr, "gt reviewer exec: output files in %s\n", dir)
}

// tailWriter passes the first outputHeadLimit bytes through as they arrive, then
// holds the last outputTailLimit bytes of the rest for flush, so a long run
// ends with its own last lines.
type tailWriter struct {
	w       io.Writer
	passed  int
	tail    []byte
	dropped int
}

func (t *tailWriter) Write(p []byte) (int, error) {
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
	if t.dropped > 0 {
		fmt.Fprintf(t.w, "\n[gt: %d bytes of output omitted]\n", t.dropped)
	}
	_, _ = t.w.Write(t.tail)
	t.tail, t.dropped = nil, 0
}
