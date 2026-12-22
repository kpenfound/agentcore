package agent

import (
	"time"

	"golang.org/x/sys/unix"
)

func observeProcessExit(pid int) <-chan time.Time {
	fd, err := unix.Kqueue()
	if err != nil {
		return nil
	}
	unix.CloseOnExec(fd)
	change := unix.Kevent_t{Ident: uint64(pid), Filter: unix.EVFILT_PROC, Flags: unix.EV_ADD | unix.EV_ONESHOT, Fflags: unix.NOTE_EXIT}
	if _, err := unix.Kevent(fd, []unix.Kevent_t{change}, nil, nil); err != nil {
		_ = unix.Close(fd)
		return nil
	}
	exited := make(chan time.Time, 1)
	go func() {
		defer close(exited)
		defer unix.Close(fd)
		events := make([]unix.Kevent_t, 1)
		for {
			n, err := unix.Kevent(fd, nil, events, nil)
			if err == unix.EINTR {
				continue
			}
			if err == nil && n == 1 && events[0].Fflags&unix.NOTE_EXIT != 0 {
				exited <- time.Now().UTC()
			}
			return
		}
	}()
	return exited
}
