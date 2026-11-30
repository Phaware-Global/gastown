//go:build !windows

package reviewer

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A version manager's "go" shim finds its toolchain through HOME, so the
// toolchain it picks now must come first on the PR command's PATH.
func TestWithGoEnvKeepsTheToolchainInUse(t *testing.T) {
	bin := t.TempDir()
	shim := "#!/bin/sh\necho '{\"GOROOT\":\"/opt/go-1\",\"GOPATH\":\"/real/go\"}'\n"
	if err := os.WriteFile(filepath.Join(bin, "go"), []byte(shim), 0o700); err != nil { //nolint:gosec // a test script
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)

	got := map[string]string{}
	for _, entry := range prCommandEnv(withGoEnv([]string{"PATH=/usr/bin"}, bin), nil, bin, "/checkout") {
		name, value, _ := strings.Cut(entry, "=")
		got[name] = value
	}
	if want := "/opt/go-1/bin" + string(os.PathListSeparator) + "/usr/bin"; got["PATH"] != want {
		t.Errorf("PATH = %q, want %q", got["PATH"], want)
	}
	if got["GOPATH"] != "/real/go" {
		t.Errorf("GOPATH = %q, want /real/go", got["GOPATH"])
	}
}
