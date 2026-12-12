package main

import (
	"context"

	"golang.org/x/sys/unix"
)

func pidfdAlive(ctx context.Context, fd int, poll func([]unix.PollFd, int) (int, error)) bool {
	if fd < 0 || ctx.Err() != nil {
		return false
	}
	fds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
	n, err := poll(fds, 0)
	// A signal can interrupt even a zero-time poll. Check the same held
	// descriptor once more while the original observation is still active.
	if err == unix.EINTR && n == -1 && fds[0].Revents == 0 && ctx.Err() == nil {
		n, err = poll(fds, 0)
	}
	return err == nil && n == 0 && fds[0].Revents == 0 && ctx.Err() == nil
}
