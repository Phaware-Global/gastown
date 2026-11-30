//go:build linux

package workerclient

import "golang.org/x/sys/unix"

// awaitExitUnreaped blocks until the child pid has exited and returns while it
// is still a zombie: WNOWAIT observes the exit without reaping it. Until the
// caller reaps, the pid — and with it the process group id — cannot be
// reused, which is what makes a group signal after the exit safe (design
// exec-stream-reattach §3.5, "Holding the leader").
func awaitExitUnreaped(pid int) error {
	for {
		var info unix.Siginfo
		err := unix.Waitid(unix.P_PID, pid, &info, unix.WEXITED|unix.WNOWAIT, nil)
		if err != unix.EINTR {
			return err
		}
	}
}
