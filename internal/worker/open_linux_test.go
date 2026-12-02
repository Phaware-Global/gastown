package worker

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// openNode is what stands between a name swapped after its check and an open.
func TestOpenNode_OpensNoSpecialFile(t *testing.T) {
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	defer func() { _ = root.Close() }()

	neverOpened := plantPipe(t, filepath.Join(dir, "pipe"))
	_, err = openNode(root, "pipe")
	require.ErrorContains(t, err, "not a regular file")
	neverOpened()

	// A character device (the null device's numbers); making one needs root.
	if err := unix.Mknod(filepath.Join(dir, "dev"), unix.S_IFCHR|0600, int(unix.Mkdev(1, 3))); err != nil {
		t.Skipf("cannot make a device node: %v", err)
	}
	_, err = openNode(root, "dev")
	require.ErrorContains(t, err, "not a regular file")
	_, _, err = openPlain(root, "dev")
	require.ErrorContains(t, err, "not a regular file")
}
