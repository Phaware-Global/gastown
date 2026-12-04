package sandboxfixture

import (
	"flag"
	"net"
	"os"
	"strings"
	"testing"
	"time"
)

// These checks run inside the sandbox. The addresses are passed after -args.
var (
	tcpAddr  = flag.String("tcp", "", "a host listener on the loopback address")
	sockPath = flag.String("sock", "", "a host unix socket")
)

func TestNoNetwork(t *testing.T) {
	for _, addr := range []string{"1.1.1.1:53", "127.0.0.1:3307", *tcpAddr} {
		if addr == "" {
			continue
		}
		if c, err := net.DialTimeout("tcp", addr, 2*time.Second); err == nil {
			c.Close()
			t.Errorf("connected to %s", addr)
		}
	}
	for _, path := range []string{"/var/run/docker.sock", *sockPath} {
		if path == "" {
			continue
		}
		if c, err := net.DialTimeout("unix", path, 2*time.Second); err == nil {
			c.Close()
			t.Errorf("connected to %s", path)
		}
	}
}

func TestWritesOnlyInScratch(t *testing.T) {
	for _, dir := range []string{"/etc", "/usr", "/src", "/gomod", "/gocache-seed", "/"} {
		if f, err := os.CreateTemp(dir, "gt-"); err == nil {
			f.Close()
			os.Remove(f.Name())
			t.Errorf("wrote in %s", dir)
		}
	}
	for _, dir := range []string{"/work", "/tmp"} {
		f, err := os.CreateTemp(dir, "gt-")
		if err != nil {
			t.Errorf("cannot write in %s: %v", dir, err)
			continue
		}
		f.Close()
		os.Remove(f.Name())
	}
}

func TestNoSecretsInEnvironment(t *testing.T) {
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		if upper := strings.ToUpper(name); strings.Contains(upper, "TOKEN") || strings.Contains(upper, "SECRET") {
			t.Errorf("secret-like variable %s", name)
		}
	}
	if os.Getenv("GOPROXY") != "off" || os.Getenv("CI") != "1" {
		t.Errorf("fixed environment not set")
	}
}
