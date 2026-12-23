package autoselect

import (
	"errors"
	"syscall"

	"golang.org/x/sys/windows"
)

// peerAnswered reports whether err shows the far end answered: a reset or a
// refusal.
func peerAnswered(err error) bool {
	return errors.Is(err, syscall.WSAECONNRESET) || errors.Is(err, windows.WSAECONNREFUSED)
}

// failedLocally reports whether err shows the device failed the conn itself:
// it has no route or no network.
func failedLocally(err error) bool {
	return errors.Is(err, windows.WSAENETUNREACH) || errors.Is(err, windows.WSAENETDOWN)
}

// stackAborted reports whether err is the stack aborting an established conn
// (WSAECONNABORTED), which Windows does both when the device loses its
// network and when retransmissions on a dead path time out.
func stackAborted(err error) bool {
	return errors.Is(err, syscall.WSAECONNABORTED)
}
