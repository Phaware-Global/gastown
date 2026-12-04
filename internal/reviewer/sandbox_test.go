package reviewer

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/steveyegge/gastown/internal/config"
)

const testDigest = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// fakeSandbox is a docker stand-in: a script that answers the preflight calls
// and records what it is asked to run. Files named hang, down, noimage, block
// rmfail and exit in its directory change what it does.
type fakeSandbox struct {
	dir string
	cfg *config.ReviewSandboxConfig
}

func newFakeSandbox(t *testing.T) *fakeSandbox {
	t.Helper()
	dir := t.TempDir()
	script := `#!/bin/sh
d="$(dirname "$0")"
case "$1" in
version) [ -e "$d/hang" ] && sleep 10; [ -e "$d/down" ] && exit 1; echo 29.0.0 ;;
image) [ -e "$d/noimage" ] && exit 1; echo ` + testDigest + ` ;;
run)
	printf '%s\n' "$@" > "$d/run.args"
	echo hello; echo oops >&2
	[ -e "$d/block" ] && { while [ ! -e "$d/removed" ]; do sleep 0.05; done; exit 137; }
	exit "$(cat "$d/exit" 2>/dev/null || echo 0)" ;;
rm) printf '%s\n' "$@" >> "$d/rm.args"; [ -e "$d/rmfail" ] && exit 1; : > "$d/removed" ;;
esac
`
	bin := filepath.Join(dir, "docker")
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	mod, build := filepath.Join(dir, "mod"), filepath.Join(dir, "build")
	for _, d := range []string{mod, build} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return &fakeSandbox{dir: dir, cfg: &config.ReviewSandboxConfig{
		Profile: "go", Docker: bin, Image: "gt-pr-go", ImageDigest: testDigest, ModCache: mod, BuildCache: build,
	}}
}

func (f *fakeSandbox) touch(t *testing.T, name string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(f.dir, name), []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// gitCheckout makes a git repository with one tracked file and returns it.
func gitCheckout(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "tracked.txt"), []byte("t"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"init", "-q"}, {"add", "tracked.txt"}} {
		if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	return dir
}

func (f *fakeSandbox) ran() bool {
	_, err := os.Stat(filepath.Join(f.dir, "run.args"))
	return err == nil
}

func TestSandboxArgvExact(t *testing.T) {
	cfg := &config.ReviewSandboxConfig{ImageDigest: testDigest, ModCache: "/m", BuildCache: "/b", CPUs: "1.5", Memory: "2g", PidsLimit: 100}
	got := sandboxArgv(cfg, "gt-pr-sandbox-x", "/co", "/out/run", []string{"go", "test", "./..."})
	want := []string{
		"run", "--rm", "--name", "gt-pr-sandbox-x", "--pull=never", "--network", "none", "--read-only",
		"--cap-drop", "ALL", "--security-opt", "no-new-privileges", "--user", "65532:65532",
		"--pids-limit", "100", "--memory", "2g", "--memory-swap", "2g", "--cpus", "1.5",
		"--workdir", "/work",
		"-v", "/co:/src:ro", "-v", "/m:/gomod:ro", "-v", "/b:/gocache-seed:ro",
		"--tmpfs", "/work:rw,exec,nosuid,size=1g,uid=65532,gid=65532",
		"--tmpfs", "/gocache:rw,exec,nosuid,size=2g,uid=65532,gid=65532",
		"--tmpfs", "/tmp:rw,exec,nosuid,size=512m,uid=65532,gid=65532",
		"--tmpfs", "/home/runner:rw,exec,nosuid,size=64m,uid=65532,gid=65532",
		"-v", "/out/run:/out",
		"-e", "CI=1", "-e", "GOFLAGS=-mod=mod -buildvcs=false", "-e", "GOPROXY=off", "-e", "GOTOOLCHAIN=local",
		"-e", "TZ=UTC", "-e", "LANG=C.UTF-8", "-e", "HOME=/home/runner", "-e", "TMPDIR=/tmp",
		"-e", "GOPATH=/tmp/gopath", "-e", "GOMODCACHE=/gomod", "-e", "GOCACHE=/gocache",
		"--entrypoint", "/bin/sh", testDigest, "-c", sandboxScript, "sh", "go", "test", "./...",
	}
	if !slices.Equal(got, want) {
		t.Errorf("argv mismatch\n got: %q\nwant: %q", got, want)
	}
}

func TestSandboxArgvCommandStaysAfterImage(t *testing.T) {
	hostile := []string{"--privileged", "-v", "/:/host", "--network=host", "--env-file=/etc/passwd", "--cap-add", "ALL"}
	base := sandboxArgv(&config.ReviewSandboxConfig{ImageDigest: testDigest}, "n", "/co", "", nil)
	got := sandboxArgv(&config.ReviewSandboxConfig{ImageDigest: testDigest}, "n", "/co", "", hostile)
	if !slices.Equal(got[:len(base)], base) || !slices.Equal(got[len(base):], hostile) {
		t.Errorf("the command changed the docker flags: %q", got)
	}
	if i := slices.Index(got, testDigest); i < 0 || slices.Contains(got[:i], "--privileged") {
		t.Errorf("a flag reached docker before the image: %q", got)
	}
}

func TestSandboxFailsClosed(t *testing.T) {
	checkoutWith := func(name string) func(*fakeSandbox, *SandboxOptions) {
		return func(f *fakeSandbox, o *SandboxOptions) {
			o.Checkout = filepath.Join(f.dir, name)
			_ = os.Mkdir(o.Checkout, 0o755)
		}
	}
	cases := map[string]func(*fakeSandbox, *SandboxOptions){
		"no settings":             func(_ *fakeSandbox, o *SandboxOptions) { o.Config = nil },
		"no profile":              func(f *fakeSandbox, _ *SandboxOptions) { f.cfg.Profile = "" },
		"unknown profile":         func(f *fakeSandbox, _ *SandboxOptions) { f.cfg.Profile = "node" },
		"relative docker":         func(f *fakeSandbox, _ *SandboxOptions) { f.cfg.Docker = "docker" },
		"missing docker":          func(f *fakeSandbox, _ *SandboxOptions) { f.cfg.Docker += "-gone" },
		"docker is a dir":         func(f *fakeSandbox, _ *SandboxOptions) { f.cfg.Docker = f.dir },
		"docker group-write":      func(f *fakeSandbox, _ *SandboxOptions) { _ = os.Chmod(f.cfg.Docker, 0o775) },
		"docker world-write":      func(f *fakeSandbox, _ *SandboxOptions) { _ = os.Chmod(f.cfg.Docker, 0o757) },
		"missing mod cache":       func(f *fakeSandbox, _ *SandboxOptions) { f.cfg.ModCache += "-gone" },
		"mod cache group-write":   func(f *fakeSandbox, _ *SandboxOptions) { _ = os.Chmod(f.cfg.ModCache, 0o775) },
		"build cache world-write": func(f *fakeSandbox, _ *SandboxOptions) { _ = os.Chmod(f.cfg.BuildCache, 0o777) },
		"cache is a file":         func(f *fakeSandbox, _ *SandboxOptions) { f.cfg.BuildCache = f.cfg.Docker },
		"relative cache":          func(f *fakeSandbox, _ *SandboxOptions) { f.cfg.ModCache = "mod" },
		"unmountable cache": func(f *fakeSandbox, _ *SandboxOptions) {
			f.cfg.ModCache = filepath.Join(f.dir, "a:b")
			_ = os.Mkdir(f.cfg.ModCache, 0o755)
		},
		"docker inside checkout": func(f *fakeSandbox, o *SandboxOptions) { o.Checkout = f.dir },
		"cache inside checkout": func(f *fakeSandbox, o *SandboxOptions) {
			o.Checkout = filepath.Dir(f.dir)
			f.cfg.ModCache = f.dir
		},
		"checkout with colon": checkoutWith("a:b"),
		"checkout with comma": checkoutWith("a,b"),
		"missing checkout":    func(f *fakeSandbox, o *SandboxOptions) { o.Checkout = filepath.Join(f.dir, "gone") },
		"bad digest":          func(f *fakeSandbox, _ *SandboxOptions) { f.cfg.ImageDigest = "latest" },
		"no image name":       func(f *fakeSandbox, _ *SandboxOptions) { f.cfg.Image = "" },
		"bad cpu limit":       func(f *fakeSandbox, _ *SandboxOptions) { f.cfg.CPUs = "2 --privileged" },
		"bad memory limit":    func(f *fakeSandbox, _ *SandboxOptions) { f.cfg.Memory = "4g,x" },
		"missing out dir":     func(f *fakeSandbox, o *SandboxOptions) { o.OutDir = filepath.Join(f.dir, "gone") },
		"daemon down":         func(f *fakeSandbox, _ *SandboxOptions) { f.touch(t, "down") },
		"daemon hangs": func(f *fakeSandbox, _ *SandboxOptions) {
			f.touch(t, "hang")
			t.Cleanup(func(old time.Duration) func() { return func() { daemonTimeout = old } }(daemonTimeout))
			daemonTimeout = 200 * time.Millisecond
		},
		"image absent": func(f *fakeSandbox, _ *SandboxOptions) { f.touch(t, "noimage") },
		"image moved": func(f *fakeSandbox, _ *SandboxOptions) {
			f.cfg.ImageDigest = "sha256:" + strings.Repeat("f", 64)
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFakeSandbox(t)
			opts := SandboxOptions{Config: f.cfg, Checkout: gitCheckout(t)}
			mutate(f, &opts)
			var out, errOut bytes.Buffer
			code, err := RunSandbox(opts, []string{"go", "test"}, &out, &errOut)
			var unavail *SandboxUnavailableError
			if !errors.As(err, &unavail) {
				t.Fatalf("got code %d, err %v; want SandboxUnavailableError", code, err)
			}
			if f.ran() || out.Len() > 0 {
				t.Errorf("the command was started")
			}
		})
	}
}

func TestRunSandboxPassesExitCodeAndOutput(t *testing.T) {
	f := newFakeSandbox(t)
	if err := os.WriteFile(filepath.Join(f.dir, "exit"), []byte("7"), 0o600); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	code, err := RunSandbox(SandboxOptions{Config: f.cfg, Checkout: gitCheckout(t)}, []string{"go", "test"}, &out, &errOut)
	if err != nil || code != 7 {
		t.Fatalf("code %d, err %v; want 7", code, err)
	}
	if out.String() != "hello\n" || errOut.String() != "oops\n" {
		t.Errorf("output %q, %q", out.String(), errOut.String())
	}
	rm, _ := os.ReadFile(filepath.Join(f.dir, "rm.args"))
	if !strings.Contains(string(rm), "gt-pr-sandbox-") {
		t.Errorf("the named container was not removed: %q", rm)
	}
}

func TestRunSandboxTimeoutRemovesContainer(t *testing.T) {
	f := newFakeSandbox(t)
	f.touch(t, "block")
	var out, errOut bytes.Buffer
	code, err := RunSandbox(SandboxOptions{Config: f.cfg, Checkout: gitCheckout(t), Timeout: 300 * time.Millisecond}, []string{"sleep", "60"}, &out, &errOut)
	if err != nil || code != 124 {
		t.Fatalf("code %d, err %v; want 124", code, err)
	}
	if !strings.Contains(errOut.String(), "timed out") {
		t.Errorf("no timeout notice: %q", errOut.String())
	}
	if _, err := os.Stat(filepath.Join(f.dir, "removed")); err != nil {
		t.Errorf("container not removed on timeout")
	}
}

// 111 and 125-127 from docker mean the command never started, whatever the
// output says; the container's script never reports them for the command.
func TestRunSandboxDockerFailureIsNotARun(t *testing.T) {
	for _, exit := range []string{"111", "125", "126", "127"} {
		f := newFakeSandbox(t)
		if err := os.WriteFile(filepath.Join(f.dir, "exit"), []byte(exit), 0o600); err != nil {
			t.Fatal(err)
		}
		var out, errOut bytes.Buffer
		_, err := RunSandbox(SandboxOptions{Config: f.cfg, Checkout: gitCheckout(t)}, []string{"go", "test"}, &out, &errOut)
		var unavail *SandboxUnavailableError
		if !errors.As(err, &unavail) {
			t.Errorf("exit %s: err %v, want SandboxUnavailableError", exit, err)
		}
	}
}

// The script reports the command's own reserved codes as 1 and its failed setup
// as 111, with nothing the command prints able to change either.
func TestSandboxScriptReservesCodes(t *testing.T) {
	root := t.TempDir()
	script := strings.NewReplacer("/src", root+"/src", "/work", root+"/work", "/gocache", root+"/gocache", "/out", root+"/none").Replace(sandboxScript)
	for _, d := range []string{"src", "work", "gocache"} {
		if err := os.Mkdir(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	run := func(cmd string) int {
		err := exec.Command("sh", "-c", script, "sh", "30", "", "sh", "-c", cmd).Run()
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return exit.ExitCode()
		}
		return 0
	}
	for cmd, want := range map[string]int{
		"exit 0": 0, "exit 3": 3, "exit 111": 1, "exit 125": 1, "exit 127": 1, "nosuchcmd-xyz": 1,
		`echo "sandbox unavailable; PR command not run"; exit 111`: 1,
	} {
		if got := run(cmd); got != want {
			t.Errorf("%q: exit %d, want %d", cmd, got, want)
		}
	}
	if err := os.RemoveAll(filepath.Join(root, "src")); err != nil {
		t.Fatal(err)
	}
	if got := run("true"); got != 111 {
		t.Errorf("failed setup: exit %d, want 111", got)
	}
}

// A container that will not go away must not hold the run past the grace.
func TestRunSandboxTimeoutKillsStuckClient(t *testing.T) {
	old := killGrace
	killGrace = 200 * time.Millisecond
	t.Cleanup(func() { killGrace = old })
	f := newFakeSandbox(t)
	f.touch(t, "block")
	f.touch(t, "rmfail")
	var out, errOut bytes.Buffer
	start := time.Now()
	code, err := RunSandbox(SandboxOptions{Config: f.cfg, Checkout: gitCheckout(t), Timeout: 200 * time.Millisecond}, []string{"sleep", "60"}, &out, &errOut)
	if err != nil || code != 124 {
		t.Fatalf("code %d, err %v; want 124", code, err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("took %s", d)
	}
}

func TestFinishOutReportsFailedRemoval(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root removes anything")
	}
	dir := filepath.Join(t.TempDir(), "run")
	locked := filepath.Join(dir, "sub")
	if err := os.MkdirAll(locked, 0o755); err != nil {
		t.Fatal(err)
	}
	big := filepath.Join(locked, "big")
	if err := os.WriteFile(big, nil, 0o600); err != nil || os.Truncate(big, sandboxOutCap+1) != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })
	var msg bytes.Buffer
	finishOut(dir, &msg)
	if !strings.Contains(msg.String(), "could not remove") || strings.Contains(msg.String(), "discarded") {
		t.Errorf("message %q", msg.String())
	}
}

func TestRunSandboxOutDir(t *testing.T) {
	f := newFakeSandbox(t)
	out := t.TempDir()
	var stdout, stderr bytes.Buffer
	if _, err := RunSandbox(SandboxOptions{Config: f.cfg, Checkout: gitCheckout(t), OutDir: out}, []string{"true"}, &stdout, &stderr); err != nil {
		t.Fatal(err)
	}
	args, _ := os.ReadFile(filepath.Join(f.dir, "run.args"))
	entries, _ := os.ReadDir(out)
	if len(entries) != 1 || !strings.Contains(string(args), filepath.Join(out, entries[0].Name())+":/out") {
		t.Errorf("run directory %v not mounted at /out:\n%s", entries, args)
	}
}

func TestTailWriterKeepsHeadAndTail(t *testing.T) {
	var out bytes.Buffer
	w := &tailWriter{w: &out}
	chunk := strings.Repeat("x", 1000)
	total := 0
	for i := 0; total < 3<<20; i++ {
		line := chunk + "\n"
		if i == 0 {
			line = "FIRST" + line
		}
		_, _ = w.Write([]byte(line))
		total += len(line)
	}
	_, _ = w.Write([]byte("LAST\n"))
	w.flush()
	got := out.String()
	if !strings.HasPrefix(got, "FIRST") || !strings.HasSuffix(got, "LAST\n") {
		t.Errorf("head or tail lost")
	}
	if !strings.Contains(got, "bytes of output omitted") || len(got) > outputHeadLimit+outputTailLimit+100 {
		t.Errorf("output not capped: %d bytes", len(got))
	}
}

// Only tracked files are staged: untracked and ignored files stay behind, tracked
// ones come with readable modes, and a link out of the checkout is not followed.
func TestStageTrackedCopiesOnlyTrackedFiles(t *testing.T) {
	co := gitCheckout(t)
	write := func(name string, mode os.FileMode) {
		t.Helper()
		path := filepath.Join(co, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(name), mode); err != nil {
			t.Fatal(err)
		}
	}
	write("pkg/run.sh", 0o700)
	write("secret.json", 0o600)
	if err := os.Symlink("/etc/hosts", filepath.Join(co, "hosts")); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"add", "pkg/run.sh", "secret.json", "hosts"}} {
		if out, err := exec.Command("git", append([]string{"-C", co}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	write("untracked.txt", 0o644)
	write(".codegraph/index.db", 0o644)
	if err := os.WriteFile(filepath.Join(co, ".gitignore"), []byte("ignored.bin\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	write("ignored.bin", 0o644)

	stage, err := stageTracked(co)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(stage) })
	for _, name := range []string{"untracked.txt", ".codegraph", "ignored.bin", ".gitignore", ".git"} {
		if _, err := os.Lstat(filepath.Join(stage, name)); err == nil {
			t.Errorf("%s was staged", name)
		}
	}
	for name, want := range map[string]os.FileMode{"tracked.txt": 0o644, "secret.json": 0o644, "pkg/run.sh": 0o755} {
		if info, err := os.Lstat(filepath.Join(stage, name)); err != nil || info.Mode().Perm() != want {
			t.Errorf("%s: %v, %v; want mode %v", name, info, err, want)
		}
	}
	if target, err := os.Readlink(filepath.Join(stage, "hosts")); err != nil || target != "/etc/hosts" {
		t.Errorf("link: %q, %v", target, err)
	}
}

// RunSandbox mounts the staged copy, never the checkout itself.
func TestRunSandboxMountsStagedCopy(t *testing.T) {
	f := newFakeSandbox(t)
	co := gitCheckout(t)
	var out, errOut bytes.Buffer
	if _, err := RunSandbox(SandboxOptions{Config: f.cfg, Checkout: co, Subdir: "pkg"}, []string{"true"}, &out, &errOut); err != nil {
		t.Fatal(err)
	}
	args, err := os.ReadFile(filepath.Join(f.dir, "run.args"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(args), co+":/src") || !strings.Contains(string(args), "gt-sandbox-src-") {
		t.Errorf("the checkout was mounted: %s", args)
	}
	if !strings.Contains(string(args), "\npkg\ntrue\n") {
		t.Errorf("the subdirectory did not reach the script: %s", args)
	}
}

// The script runs the command in the subdirectory of /work it is given.
func TestSandboxScriptRunsInSubdir(t *testing.T) {
	root := t.TempDir()
	script := strings.NewReplacer("/src", root+"/src", "/work", root+"/work", "/gocache", root+"/gocache", "/out", root+"/none").Replace(sandboxScript)
	if err := os.MkdirAll(filepath.Join(root, "src", "pkg", "deep"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{"work", "gocache"} {
		if err := os.Mkdir(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for sub, want := range map[string]string{"": "work", "pkg/deep": "work/pkg/deep"} {
		out, err := exec.Command("sh", "-c", script, "sh", "30", sub, "pwd").Output()
		if err != nil || !strings.HasSuffix(strings.TrimSpace(string(out)), want) {
			t.Errorf("subdir %q: ran in %q, %v; want ...%s", sub, out, err, want)
		}
	}
	if err := exec.Command("sh", "-c", script, "sh", "30", "missing", "true").Run(); err == nil {
		t.Error("a missing subdirectory did not fail the setup")
	}
}
