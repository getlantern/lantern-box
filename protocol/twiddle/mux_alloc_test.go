//go:build !race

// The race detector makes sync.Pool drop a random share of what is returned
// to it, so a correct pool still misses and allocates there: this budget only
// holds in a normal build.

package twiddle

import (
	"net"
	"testing"
)

type discardConn struct{ net.Conn }

func (discardConn) Write(b []byte) (int, error) { return len(b), nil }

// TestMuxConnReusesItsBufferForFullWindowFrames: a frame as large as the
// stream window must find its buffer in the pool after the first, not cost a
// fresh 256 KiB allocation and copy each time.
func TestMuxConnReusesItsBufferForFullWindowFrames(t *testing.T) {
	c := newMuxConn(discardConn{})
	body := make([]byte, 256<<10)
	hdr := header(yamuxTypeData, uint32(len(body)))
	send := func() {
		c.Write(hdr)
		c.Write(body)
	}
	send()
	if allocs := testing.AllocsPerRun(20, send); allocs >= 1 {
		t.Errorf("a full-window frame allocates %.1f times; want its buffer from the pool", allocs)
	}
}
