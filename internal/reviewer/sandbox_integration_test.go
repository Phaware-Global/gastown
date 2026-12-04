package reviewer

import (
	"bytes"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/steveyegge/gastown/internal/config"
)

// sandboxImage is the local image the integration tests run in; build it from
// ops/reviewer-sandbox/gt-pr-go. They run only with GT_SANDBOX_INTEGRATION set,
// and are skipped without docker or the image.
const sandboxImage = "gt-pr-go"

const integrationEnv = "GT_SANDBOX_INTEGRATION"

func integrationConfig(t *testing.T) *config.ReviewSandboxConfig {
	t.Helper()
	if os.Getenv(integrationEnv) == "" {
		t.Skip(integrationEnv + " not set")
	}
	bin, err := exec.LookPath("docker")
	if err != nil {
		t.Skip("docker not installed")
	}
	out, err := exec.Command(bin, "image", "inspect", "--format", "{{.Id}}", sandboxImage).Output()
	if err != nil {
		t.Skipf("image %s not present", sandboxImage)
	}
	modCache, err := exec.Command("go", "env", "GOMODCACHE").Output()
	if err != nil {
		t.Skip("no go toolchain")
	}
	mod := strings.TrimSpace(string(modCache))
	if err := os.MkdirAll(mod, 0o755); err != nil {
		t.Skip("no module cache")
	}
	return &config.ReviewSandboxConfig{
		Profile: "go", Docker: bin, Image: sandboxImage, ImageDigest: strings.TrimSpace(string(out)),
		ModCache: mod, BuildCache: t.TempDir(), Timeout: "5m",
	}
}

// listen starts a host listener that counts connections.
func listen(t *testing.T, network, addr string) (net.Listener, *atomic.Int32) {
	t.Helper()
	l, err := net.Listen(network, addr)
	if err != nil {
		t.Fatal(err)
	}
	var n atomic.Int32
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			n.Add(1)
			c.Close()
		}
	}()
	t.Cleanup(func() { l.Close() })
	return l, &n
}

func runIntegration(t *testing.T, cfg *config.ReviewSandboxConfig, checkout string, command ...string) (int, string) {
	t.Helper()
	var out bytes.Buffer
	code, err := RunSandbox(SandboxOptions{Config: cfg, Checkout: checkout}, command, &out, &out)
	if err != nil {
		t.Fatalf("RunSandbox: %v", err)
	}
	return code, out.String()
}

func TestSandboxIntegrationGoTestOffline(t *testing.T) {
	cfg := integrationConfig(t)
	t.Setenv("GITHUB_TOKEN", "gt-decoy-token")
	tcp, tcpHits := listen(t, "tcp", "127.0.0.1:0")
	sockDir, err := os.MkdirTemp("/tmp", "gt-sb-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(sockDir) })
	sock := filepath.Join(sockDir, "s")
	_, sockHits := listen(t, "unix", sock)

	fixture, err := filepath.Abs("testdata/sandboxfixture")
	if err != nil {
		t.Fatal(err)
	}
	code, out := runIntegration(t, cfg, fixture,
		"go", "test", "-count=1", "-v", "./...", "-args", "-tcp="+tcp.Addr().String(), "-sock="+sock)
	if code != 0 {
		t.Fatalf("go test in the sandbox exited %d:\n%s", code, out)
	}
	if tcpHits.Load() != 0 || sockHits.Load() != 0 {
		t.Errorf("the sandbox reached a host listener (tcp %d, unix %d)", tcpHits.Load(), sockHits.Load())
	}
}

func TestSandboxIntegrationHostFilesUnreadable(t *testing.T) {
	cfg := integrationConfig(t)
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("no home directory")
	}
	hosts := filepath.Join(home, ".config", "gh", "hosts.yml")
	const marker = "gt-decoy-marker"
	if _, err := os.Stat(hosts); os.IsNotExist(err) {
		// Plant a decoy only where nothing is, and take it away afterwards.
		if err := os.MkdirAll(filepath.Dir(hosts), 0o700); err != nil {
			t.Skip("cannot plant a decoy")
		}
		if err := os.WriteFile(hosts, []byte(marker), 0o600); err != nil {
			t.Skip("cannot plant a decoy")
		}
		t.Cleanup(func() { os.Remove(hosts) })
	}
	code, out := runIntegration(t, cfg, gitCheckout(t), "cat", hosts)
	if code == 0 || strings.Contains(out, marker) {
		t.Errorf("read %s in the sandbox (exit %d): %q", hosts, code, out)
	}
}

func TestSandboxIntegrationSelftest(t *testing.T) {
	cfg := integrationConfig(t)
	code, out := runIntegration(t, cfg, gitCheckout(t), SandboxSelftest...)
	if code != 0 || !strings.Contains(out, "selftest: ok") {
		t.Errorf("selftest exited %d:\n%s", code, out)
	}
}

// The command's own 111 and 125-127 are reported as 1, so a run is never taken
// for a refusal.
func TestSandboxIntegrationReservedExitCodes(t *testing.T) {
	cfg := integrationConfig(t)
	for _, c := range []string{"111", "125", "126", "127"} {
		if code, out := runIntegration(t, cfg, gitCheckout(t), "sh", "-c", "exit "+c); code != 1 {
			t.Errorf("exit %s came back as %d:\n%s", c, code, out)
		}
	}
}

// An untracked file of the checkout is not in the container, and a run from a
// subdirectory starts in the same subdirectory of the copy.
func TestSandboxIntegrationTrackedOnlyAndSubdir(t *testing.T) {
	cfg := integrationConfig(t)
	co := gitCheckout(t)
	if err := os.WriteFile(filepath.Join(co, "untracked.txt"), []byte("u"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(co, "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(co, "pkg", "in.txt"), []byte("i"), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "-C", co, "add", "pkg/in.txt").CombinedOutput(); err != nil {
		t.Fatalf("git add: %v\n%s", err, out)
	}
	var out bytes.Buffer
	code, err := RunSandbox(SandboxOptions{Config: cfg, Checkout: co, Subdir: "pkg"},
		[]string{"sh", "-c", "pwd; ls -A . ..; test ! -e ../untracked.txt"}, &out, &out)
	if err != nil || code != 0 || !strings.HasPrefix(out.String(), "/work/pkg\n") || strings.Contains(out.String(), "untracked.txt") {
		t.Errorf("code %d, err %v, output %q", code, err, out.String())
	}
}
