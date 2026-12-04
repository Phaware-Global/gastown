//go:build !windows

package reviewer

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A version manager's shims find their tools through HOME, so the node in use
// now, with the runners installed beside it, must come first on the PR
// command's PATH. Corepack's downloaded package managers live under HOME too.
func TestRunPRCommandKeepsTheNodeInUse(t *testing.T) {
	shims, real, home := t.TempDir(), t.TempDir(), t.TempDir()
	writeScript(t, filepath.Join(shims, "node"), `echo '`+filepath.Join(real, "node")+`'`)
	writeScript(t, filepath.Join(shims, "npm"), `echo shim`)
	writeScript(t, filepath.Join(real, "node"), `echo real`)
	writeScript(t, filepath.Join(real, "npm"), `echo "real $COREPACK_HOME"`)
	corepack := filepath.Join(home, ".cache", "node", "corepack")
	if err := os.MkdirAll(corepack, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", shims)
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", "")
	t.Setenv("COREPACK_HOME", "")

	var out bytes.Buffer
	code, err := RunPRCommand([]string{"npm", "test"}, nil, nil, &out, &out)
	if want := "real " + corepack; err != nil || code != 0 || strings.TrimSpace(out.String()) != want {
		t.Errorf("code=%d err=%v output=%q, want %q", code, err, out.String(), want)
	}
}
