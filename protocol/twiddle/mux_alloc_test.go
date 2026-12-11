//go:build !race

// The race detector makes sync.Pool drop a random share of what is returned
// to it, and twiddle seals from a pool, so this budget only holds in a normal
// build.

package twiddle

import (
	"net"
	"testing"

	tw "github.com/getlantern/twiddle"
)

type discardConn struct{ net.Conn }

func (discardConn) Write(b []byte) (int, error) { return len(b), nil }

// TestMuxConnFramesCostNoAllocation: passing a data frame through muxConn to a
// real twiddle conn allocates nothing, from a small frame to a full-window
// one: no joined copy of header and body, and no slice built per call.
func TestMuxConnFramesCostNoAllocation(t *testing.T) {
	sess, err := tw.DeriveSession(make([]byte, 32), make([]byte, 32), tw.TLS_AES_128_GCM_SHA256, []byte("transcript"))
	if err != nil {
		t.Fatal(err)
	}
	conn, err := tw.NewConn(discardConn{}, sess, false, tw.BrowsingShaper(true))
	if err != nil {
		t.Fatal(err)
	}
	c := newMuxConn(conn, nil)
	for _, size := range []int{1400, 32 << 10, 256 << 10} {
		body := make([]byte, size)
		hdr := header(yamuxTypeData, uint32(size))
		send := func() {
			c.Write(hdr)
			c.Write(body)
		}
		send()
		if allocs := testing.AllocsPerRun(20, send); allocs != 0 {
			t.Errorf("a %d-byte frame allocates %.1f times on its way through muxConn and twiddle's seal path; want none (after a twiddle bump, check twiddle's own allocation tests first)", size, allocs)
		}
	}
}
