package worker

import (
	"fmt"
	"os"
	"strconv"

	"golang.org/x/sys/unix"
)

// openNode opens a file or directory under root. It first takes an O_PATH
// handle, which runs no driver and blocks on no pipe, and reopens that same
// inode only if it is one of the two. So nothing else is ever opened, even if
// the name changes after the caller checked it.
func openNode(root *os.Root, name string) (*os.File, error) {
	pin, err := root.OpenFile(name, unix.O_PATH, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = pin.Close() }()
	fi, err := pin.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() && !fi.IsDir() {
		return nil, fmt.Errorf("%s is not a regular file or directory", name)
	}
	return os.Open("/proc/self/fd/" + strconv.Itoa(int(pin.Fd())))
}
