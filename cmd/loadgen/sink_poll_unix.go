//go:build linux || darwin

package main

import (
	"net"
	"runtime"
	"syscall"

	"golang.org/x/sys/unix"
)

const canSeePeerClose = true

// pollRDHUP is Linux's POLLRDHUP, which reports the peer's close while
// unread data is still queued. macOS reports that as POLLHUP, and only if
// POLLHUP is asked for.
const pollRDHUP = 0x2000

// peerGone reports whether conn's peer has closed or reset the connection,
// without reading from it.
func peerGone(conn net.Conn) bool {
	sc, ok := conn.(syscall.Conn)
	if !ok {
		return false
	}
	raw, err := sc.SyscallConn()
	if err != nil {
		return true
	}
	var events int16 = unix.POLLHUP
	if runtime.GOOS == "linux" {
		events |= pollRDHUP
	}
	gone := false
	err = raw.Control(func(fd uintptr) {
		fds := []unix.PollFd{{Fd: int32(fd), Events: events}}
		n, err := unix.Poll(fds, 0)
		gone = err == nil && n > 0 && fds[0].Revents&(unix.POLLHUP|unix.POLLERR|unix.POLLNVAL|events) != 0
	})
	return gone || err != nil
}
