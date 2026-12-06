package quicinitial

import (
	"crypto/rand"
	"fmt"
	"io"
	mrand "math/rand/v2"
)

// maxJunkLen keeps junk under the 1200 bytes at which a QUIC server answers a
// long-header packet of unknown version with a Version Negotiation packet. A
// reply would put a recognizable server datagram on a flow meant to open with
// bytes nobody can parse.
const maxJunkLen = 1199

// JunkSpec describes the random datagrams a client sends on a new UDP flow
// before its first Initial. A censor that takes a flow's first datagram for the
// Initial, and stops inspecting the flow when it can't parse it, never looks at
// the real one. A QUIC server drops the junk without answering.
type JunkSpec struct {
	// Count is how many datagrams to send. Zero sends none.
	Count int `json:"count,omitempty"`
	// Min and Max bound each datagram's size in bytes. Zero means 8 and 64.
	Min int `json:"min,omitempty"`
	Max int `json:"max,omitempty"`
}

// DefaultJunk is one datagram of 8 to 64 bytes.
var DefaultJunk = JunkSpec{Count: 1, Min: 8, Max: 64}

func (j JunkSpec) sizes() (lo, hi int) {
	lo, hi = j.Min, j.Max
	if lo == 0 {
		lo = DefaultJunk.Min
	}
	if hi == 0 {
		hi = max(lo, DefaultJunk.Max)
	}
	return lo, hi
}

// Validate reports whether the spec is one Write can carry out.
func (j JunkSpec) Validate() error {
	lo, hi := j.sizes()
	if j.Count < 0 || j.Count > 16 {
		return fmt.Errorf("junk count %d: must be between 0 and 16", j.Count)
	}
	if lo < 1 || hi < lo || hi > maxJunkLen {
		return fmt.Errorf("junk size %d to %d: must be within 1 to %d bytes", lo, hi, maxJunkLen)
	}
	return nil
}

// Write sends the junk datagrams to w, a flow's UDP socket before QUIC takes it
// over. Each has the QUIC long-header bit set: quic-go drops a long-header
// packet under 1200 bytes with an unsupported version before it considers
// version negotiation.
func (j JunkSpec) Write(w io.Writer) error {
	if err := j.Validate(); err != nil {
		return err
	}
	lo, hi := j.sizes()
	for range j.Count {
		junk := make([]byte, lo+mrand.IntN(hi-lo+1))
		if _, err := rand.Read(junk); err != nil {
			return err
		}
		junk[0] |= 0x80
		if _, err := w.Write(junk); err != nil {
			return err
		}
	}
	return nil
}
