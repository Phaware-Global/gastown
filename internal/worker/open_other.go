//go:build !linux

package worker

import (
	"os"
	"syscall"
)

// openNode opens a file or directory under root. There is no portable handle
// that opens nothing, so a name swapped for a special file after the caller
// checked it is opened (without blocking) before the caller rejects it.
func openNode(root *os.Root, name string) (*os.File, error) {
	return root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
}
