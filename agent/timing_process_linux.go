package agent

import (
	"time"

	"golang.org/x/sys/unix"
)

// A pidfd becomes readable on exit, even while the runner still owns the
// child's wait status and is draining the streams.
func observeProcessExit(pid int) <-chan time.Time {
	fd, err := unix.PidfdOpen(pid, 0)
	if err != nil {
		return nil
	}
	exited := make(chan time.Time, 1)
	go func() {
		defer close(exited)
		defer unix.Close(fd)
		fds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
		for {
			_, err := unix.Poll(fds, -1)
			if err == unix.EINTR {
				continue
			}
			if err == nil && fds[0].Revents&unix.POLLIN != 0 {
				exited <- time.Now().UTC()
			}
			return
		}
	}()
	return exited
}
