package autoselect

import (
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"golang.org/x/sys/windows"
)

func TestPeerAnswered(t *testing.T) {
	assert.True(t, peerAnswered(opErr("wsarecv", syscall.WSAECONNRESET)))
	assert.True(t, peerAnswered(opErr("connectex", windows.WSAECONNREFUSED)))
	assert.False(t, peerAnswered(opErr("wsasend", syscall.WSAECONNABORTED)))
	assert.False(t, peerAnswered(nil))
}

func TestFailedLocally(t *testing.T) {
	assert.True(t, failedLocally(opErr("connectex", windows.WSAENETUNREACH)))
	assert.True(t, failedLocally(opErr("wsasend", windows.WSAENETDOWN)))
	assert.False(t, failedLocally(opErr("wsarecv", syscall.WSAECONNABORTED)), "a dead path's timeout aborts too")
	assert.True(t, lostTransport(opErr("wsarecv", syscall.WSAECONNABORTED)), "so it is charged only if the network held")
	assert.False(t, failedLocally(opErr("wsarecv", syscall.WSAECONNRESET)))
	assert.False(t, failedLocally(nil))
}

// peerResetErr is a reset by the far end, as this platform reports it.
func peerResetErr() error { return opErr("wsarecv", syscall.WSAECONNRESET) }
