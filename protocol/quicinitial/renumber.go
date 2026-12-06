package quicinitial

import (
	"cmp"
	"slices"
)

const (
	// maxPackets is how many packets a layout may split one into.
	maxPackets = 4
	// maxTracked bounds the packet numbers a Rewriter follows. A handshake
	// sends a handful of Initial packets; past this one stops splitting.
	maxTracked = 256
	// minPayload is the least a payload must hold for the packet to carry the
	// 16 bytes header protection samples, after a packet number of 1 to 4.
	minPayload = 20
)

// numbering maps the packet numbers on the wire to the ones the QUIC stack
// used. Splitting a packet takes numbers the stack never issued, so from then
// on the wire has its own sequence, and the server's ACKs, which name wire
// numbers, are translated back before the stack sees them: an ACK for a packet
// it never sent would end the connection.
type numbering struct {
	next   uint64
	wires  map[uint64][]uint64 // stack's number -> wire numbers carrying it
	acked  map[uint64]bool     // wire numbers the server has acknowledged
	active bool                // a wire number has differed from the stack's
}

// assign returns count wire numbers for the packet the stack numbered pn.
func (n *numbering) assign(pn uint64, count int) []uint64 {
	if n.wires == nil {
		n.wires, n.acked = map[uint64][]uint64{}, map[uint64]bool{}
	}
	out := make([]uint64, count)
	for i := range out {
		// While nothing has been split the wire number is the stack's own,
		// which may skip ahead.
		w := max(n.next, pn)
		n.next = w + 1
		out[i] = w
		if w != pn {
			n.active = true
		}
	}
	n.wires[pn] = out
	return out
}

func (n *numbering) full() bool { return len(n.wires) >= maxTracked }

// translate rewrites the ACK frames of a server Initial packet's payload from
// wire numbers to the stack's. A packet the stack sent counts as acknowledged
// once every wire packet that carried a part of it is. It reports false for a
// payload it can't parse.
func (n *numbering) translate(payload []byte) ([]byte, bool) {
	out := make([]byte, 0, len(payload))
	for len(payload) > 0 {
		typ, typeLen, err := readVarint(payload)
		if err != nil {
			return nil, false
		}
		var size int
		switch typ {
		case framePadding, framePing:
			size = typeLen
		case frameCrypto:
			_, offsetLen, err := readVarint(payload[typeLen:])
			if err != nil {
				return nil, false
			}
			length, lengthLen, err := readVarint(payload[typeLen+offsetLen:])
			if err != nil || length > uint64(len(payload)) {
				return nil, false
			}
			size = typeLen + offsetLen + lengthLen + int(length)
		case frameConnectionClose:
			if size, err = connectionCloseLen(payload, typeLen); err != nil {
				return nil, false
			}
		case frameAck, frameAckECN:
			if size, err = ackFrameLen(payload, typeLen, typ == frameAckECN); err != nil {
				return nil, false
			}
			frame, ok := n.translateAck(payload[:size], typeLen, typ == frameAckECN)
			if !ok {
				return nil, false
			}
			out = append(out, frame...)
			payload = payload[size:]
			continue
		default:
			return nil, false
		}
		if size > len(payload) {
			return nil, false
		}
		out = append(out, payload[:size]...)
		payload = payload[size:]
	}
	return out, true
}

// translateAck returns the ACK frame to show the stack in place of frame, or
// nothing if the frame acknowledges no whole packet of the stack's yet.
func (n *numbering) translateAck(frame []byte, typeLen int, ecn bool) ([]byte, bool) {
	pos := typeLen
	next := func() uint64 {
		v, size, _ := readVarint(frame[pos:]) // ackFrameLen has checked the frame
		pos += size
		return v
	}
	largest, delay, rangeCount, first := next(), next(), next(), next()
	if first > largest {
		return nil, false
	}
	lo := largest - first
	n.markAcked(lo, largest)
	for range rangeCount {
		gap, length := next(), next()
		if gap+2 > lo {
			return nil, false
		}
		hi := lo - gap - 2
		if length > hi {
			return nil, false
		}
		lo = hi - length
		n.markAcked(lo, hi)
	}
	counts := frame[pos:] // the ECN counts, if any

	var acked []uint64
	for pn, wires := range n.wires {
		if !slices.ContainsFunc(wires, func(w uint64) bool { return !n.acked[w] }) {
			acked = append(acked, pn)
		}
	}
	if len(acked) == 0 {
		return nil, true
	}
	slices.SortFunc(acked, func(a, b uint64) int { return cmp.Compare(b, a) })
	type span struct{ hi, lo uint64 }
	spans := []span{{acked[0], acked[0]}}
	for _, pn := range acked[1:] {
		if last := &spans[len(spans)-1]; pn+1 == last.lo {
			last.lo = pn
		} else {
			spans = append(spans, span{pn, pn})
		}
	}
	out := append([]byte(nil), frame[:typeLen]...)
	out = AppendVarint(out, spans[0].hi)
	out = AppendVarint(out, delay)
	out = AppendVarint(out, uint64(len(spans)-1))
	out = AppendVarint(out, spans[0].hi-spans[0].lo)
	for i, s := range spans[1:] {
		out = AppendVarint(out, spans[i].lo-s.hi-2)
		out = AppendVarint(out, s.hi-s.lo)
	}
	return append(out, counts...), true
}

func (n *numbering) markAcked(lo, hi uint64) {
	if n.next == 0 {
		return
	}
	for w := lo; w <= min(hi, n.next-1); w++ {
		n.acked[w] = true
	}
}
