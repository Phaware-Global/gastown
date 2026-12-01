//go:build darwin

package workerclient

import "golang.org/x/sys/unix"

// awaitExitUnreaped blocks until the child pid has exited and returns without
// reaping it. Until the caller reaps, the pid — and with it the process group
// id — cannot be reused, which is what makes a group signal after the exit
// safe (design exec-stream-reattach §3.5, "Holding the leader").
//
// A kqueue process filter rather than waitid(WNOWAIT), which on this platform
// also returns for a child that has merely stopped (the reason the Go runtime
// does not use it here), and an agent on a terminal can be stopped by ^Z.
func awaitExitUnreaped(pid int) error {
	kq, err := unix.Kqueue()
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(kq) }()
	change := []unix.Kevent_t{{
		Ident:  uint64(pid),
		Filter: unix.EVFILT_PROC,
		Flags:  unix.EV_ADD | unix.EV_ONESHOT,
		Fflags: unix.NOTE_EXIT,
	}}
	events := make([]unix.Kevent_t, 1)
	for {
		n, err := unix.Kevent(kq, change, events, nil)
		switch {
		case err == unix.EINTR:
			continue
		case err == unix.ESRCH:
			// Already exited. It is our unreaped child, so the pid cannot be
			// anything else.
			return nil
		case err != nil:
			return err
		case n == 0:
			continue
		}
		if events[0].Flags&unix.EV_ERROR != 0 {
			if errno := unix.Errno(events[0].Data); errno != unix.ESRCH {
				return errno
			}
		}
		return nil
	}
}
