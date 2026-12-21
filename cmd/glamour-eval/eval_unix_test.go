//go:build unix && with_quic

package main

import (
	"runtime/debug"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
)

// Loopback closes the socket it listens on, so repeated calls in one
// process don't leak them.
func TestLoopbackClosesItsSockets(t *testing.T) {
	openFDs := func() int {
		n := 0
		var st syscall.Stat_t
		for fd := range 4096 {
			if syscall.Fstat(fd, &st) == nil {
				n++
			}
		}
		return n
	}
	requireDone(t, Loopback(job([]byte(emptySpec))), false)
	// A leaked socket is closed only by its finalizer, so the collector
	// stays off while the sockets are counted.
	defer debug.SetGCPercent(debug.SetGCPercent(-1))
	before := openFDs()
	for range 10 {
		requireDone(t, Loopback(job([]byte(emptySpec))), false)
	}
	require.LessOrEqual(t, openFDs(), before+3, "ten loopbacks left sockets open")
}
