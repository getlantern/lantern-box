package quicinitial

import (
	"errors"
	"net"
	"slices"
	"sync"
	"syscall"
)

const (
	// maxGrowth caps how many bytes re-framing may add to a datagram. Extra
	// frame headers cost a few bytes each; the cap keeps a full-size Initial
	// well inside common path MTUs.
	maxGrowth = 64
	// maxDatagram is the largest datagram re-framing will grow one to. It is
	// the most a 1500-byte IPv6 path carries and the most quic-go reads: a
	// server gets a longer datagram cut short and can't decrypt it.
	maxDatagram = 1452
	// maxStream bounds how much of the CRYPTO stream is kept to find the SNI.
	// A ClientHello with post-quantum key shares is under 2 KiB.
	maxStream = 8 << 10
)

var errUndecryptable = errors.New("not an Initial packet these keys open")

// Strategy lays out the frames of one client Initial packet. It returns the
// packet's new payload, built with the Append functions, or nil to leave the
// packet as it was sent.
//
// The server must still be able to reassemble the same CRYPTO stream: every
// byte in p.Crypto has to appear at its offset. Beyond that a layout is free to
// reorder, split and duplicate CRYPTO frames and to place padding anywhere.
type Strategy func(p *Initial) []byte

// Rewriter re-frames the Initial packets of one QUIC connection.
type Rewriter struct {
	strategy Strategy

	mu         sync.Mutex
	keys       *keys
	serverKeys *keys
	numbers    numbering
	// stream collects the CRYPTO stream as packets go by, and filled marks
	// which of its bytes have been seen, so the SNI can be located even when
	// the ClientHello spans packets.
	stream  []byte
	filled  []bool
	sni     Span
	sniDone bool
}

// NewRewriter returns a Rewriter that applies strategy.
func NewRewriter(strategy Strategy) *Rewriter {
	return &Rewriter{strategy: strategy}
}

// Rewrite is Outgoing for a layout that never splits a packet. It returns the
// first datagram Outgoing gives.
func (r *Rewriter) Rewrite(datagram []byte) []byte {
	return r.Outgoing(datagram)[0]
}

// Outgoing takes a datagram the client is about to send and returns the
// datagrams to send in its place, in order: one, unless the layout splits the
// packet. Anything that isn't a QUIC v1 Initial packet the Rewriter can
// decrypt comes back unchanged, as does a packet whose new layout doesn't fit.
func (r *Rewriter) Outgoing(datagram []byte) [][]byte {
	unchanged := [][]byte{datagram}
	h, err := parseHeader(datagram)
	if err != nil {
		return unchanged
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	k, pkt := r.open(datagram, h)
	if pkt == nil {
		return unchanged
	}
	payloads, coalesce, lengthSize := r.payloads(datagram, h, pkt)
	if payloads == nil {
		if !r.numbers.active {
			r.numbers.assign(pkt.pn, 1)
			return unchanged
		}
		// Once the wire has its own packet numbers every Initial packet has to
		// take one, whether or not its layout changes.
		payloads, coalesce, lengthSize = [][]byte{pkt.payload}, false, h.lengthSize
	}
	trailing := datagram[h.end:]
	var out [][]byte
	for i, wire := range r.numbers.assign(pkt.pn, len(payloads)) {
		numbered := *pkt
		numbered.pn = wire
		sealed := k.seal(datagram, &numbered, payloads[i], lengthSize)
		if coalesce && i > 0 {
			out[0] = append(out[0], sealed...)
		} else {
			out = append(out, sealed)
		}
	}
	out[len(out)-1] = append(out[len(out)-1], trailing...)
	return out
}

// payloads runs the layout on a packet and returns the payloads to send, each
// padded to size, or nil to send the packet as it is.
func (r *Rewriter) payloads(datagram []byte, h header, pkt *packet) (payloads [][]byte, coalesce bool, lengthSize int) {
	initial, err := parseFrames(pkt.payload)
	if err != nil {
		return nil, false, 0
	}
	r.observe(initial.Crypto)
	initial.PacketNumber = pkt.pn
	initial.SNI = r.sni
	initial.Room = max(0, min(maxGrowth, maxDatagram-len(datagram)))
	initial.Overhead = h.pnOffset + pkt.pnLen + aeadOverhead
	initial.lengthSize = h.lengthSize

	single := r.layout(initial)
	lengthSize = h.lengthSize
	switch initial.LengthSize {
	case 2, 4, 8:
		lengthSize = initial.LengthSize
	}
	original := len(pkt.payload)
	// A longer Length field grows the datagram too.
	room := min(maxGrowth, max(len(datagram), maxDatagram)-len(datagram)) - (lengthSize - h.lengthSize)
	if room < 0 {
		return nil, false, 0
	}
	payloads = slices.DeleteFunc(initial.Packets, func(p []byte) bool { return len(p) == 0 })
	switch {
	case len(payloads) > maxPackets || len(payloads) > 1 && r.numbers.full():
		return nil, false, 0
	case len(payloads) > 1 && initial.Coalesce:
		overhead := initial.Overhead + lengthSize - h.lengthSize
		total := -overhead
		for i, p := range payloads {
			payloads[i] = AppendPadding(p, minPayload-len(p))
			total += len(payloads[i]) + overhead
		}
		if total > original+room {
			return nil, false, 0
		}
		last := len(payloads) - 1
		payloads[last] = AppendPadding(payloads[last], original-total)
		return payloads, true, lengthSize
	case len(payloads) > 1:
		// A datagram that carries an Initial packet must be 1200 bytes or
		// more, so every packet fills a datagram the size of the original.
		for i, p := range payloads {
			if len(p) > original+room {
				return nil, false, 0
			}
			size := original
			if i < len(payloads)-1 {
				size += len(datagram) - h.end
			}
			payloads[i] = AppendPadding(p, size-len(p))
		}
		return payloads, false, lengthSize
	case len(payloads) == 1:
		single = payloads[0]
	}
	if single == nil || len(single) > original+room {
		return nil, false, 0
	}
	return [][]byte{AppendPadding(single, original-len(single))}, false, lengthSize
}

// Incoming takes a datagram from the server and returns the datagram to hand
// the client's QUIC stack. It differs from what arrived only once a packet has
// been split: the ACK frames of the server's Initial packets then name packet
// numbers the stack never used, and are rewritten to the ones it did.
func (r *Rewriter) Incoming(datagram []byte) []byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.numbers.active || r.serverKeys == nil {
		return datagram
	}
	h, err := parseHeader(datagram)
	if err != nil {
		return datagram
	}
	pkt, err := r.serverKeys.open(datagram, h)
	if err != nil {
		return datagram
	}
	payload, ok := r.numbers.translate(pkt.payload)
	if !ok {
		return datagram
	}
	payload = AppendPadding(payload, max(len(pkt.payload), minPayload)-len(payload))
	out := r.serverKeys.seal(datagram, pkt, payload, h.lengthSize)
	return append(out, datagram[h.end:]...)
}

// open decrypts the Initial packet at the start of datagram. Initial keys come
// from the Destination Connection ID of the connection's first Initial, and
// stay in use after the client switches to the server's connection ID, so the
// keys that worked last are tried first. A Retry starts over with keys from the
// new connection ID, which the second attempt covers.
func (r *Rewriter) open(datagram []byte, h header) (*keys, *packet) {
	if r.keys != nil {
		if pkt, err := r.keys.open(datagram, h); err == nil {
			return r.keys, pkt
		}
	}
	k, server, err := deriveKeys(h.dcid)
	if err != nil {
		return nil, nil
	}
	pkt, err := k.open(datagram, h)
	if err != nil {
		return nil, nil
	}
	// Keys that are new mean a connection that is new, or one starting over
	// after a Retry. Nothing kept about the last one applies to it.
	r.keys, r.serverKeys = k, server
	r.numbers = numbering{}
	r.stream, r.filled, r.sni, r.sniDone = nil, nil, Span{}, false
	return k, pkt
}

// layout runs the strategy. A strategy that panics, as generated code may,
// counts as declining to re-frame the packet.
func (r *Rewriter) layout(p *Initial) (payload []byte) {
	defer func() {
		if recover() != nil {
			payload, p.Packets = nil, nil
		}
	}()
	return r.strategy(p)
}

// observe records the CRYPTO data of a packet and looks for the SNI once
// enough of the ClientHello has gone by.
func (r *Rewriter) observe(chunks []Chunk) {
	if r.sniDone {
		return
	}
	for _, c := range chunks {
		if c.End() > maxStream {
			continue
		}
		if need := int(c.End()); need > len(r.stream) {
			r.stream = append(r.stream, make([]byte, need-len(r.stream))...)
			r.filled = append(r.filled, make([]bool, need-len(r.filled))...)
		}
		copy(r.stream[c.Offset:], c.Data)
		for i := c.Offset; i < c.End(); i++ {
			r.filled[i] = true
		}
	}
	prefix := 0
	for prefix < len(r.filled) && r.filled[prefix] {
		prefix++
	}
	span, result := locateSNI(r.stream[:prefix])
	if result == sniNeedMore {
		return
	}
	r.sni, r.sniDone = span, true
	r.stream, r.filled = nil, nil
}

// Decoder opens the client Initial packets of one QUIC connection, the way a
// middlebox that watches the connection would. It is meant for tests and for
// tools that score layouts.
type Decoder struct {
	rewriter Rewriter
}

// Decode opens the client Initial packet at the start of datagram and returns
// its frames and its raw payload. Like a Rewriter it remembers the keys of the
// connection's first Initial, so it also opens the Initials a client sends
// after it has switched to the server's connection ID.
func (d *Decoder) Decode(datagram []byte) (*Initial, []byte, error) {
	h, err := parseHeader(datagram)
	if err != nil {
		return nil, nil, err
	}
	_, pkt := d.rewriter.open(datagram, h)
	if pkt == nil {
		return nil, nil, errUndecryptable
	}
	initial, err := parseFrames(pkt.payload)
	if err != nil {
		return nil, pkt.payload, err
	}
	initial.PacketNumber = pkt.pn
	return initial, pkt.payload, nil
}

// packets opens every client Initial packet in datagram: the one it starts
// with and any coalesced after it. It stops at the first it can't open.
func (d *Decoder) packets(datagram []byte) []*packet {
	var out []*packet
	for len(datagram) > 0 {
		h, err := parseHeader(datagram)
		if err != nil {
			break
		}
		_, pkt := d.rewriter.open(datagram, h)
		if pkt == nil {
			break
		}
		out = append(out, pkt)
		datagram = datagram[h.end:]
	}
	return out
}

// Payloads returns the payload of every client Initial packet in datagram,
// the one it starts with and any coalesced after it, up to the first that
// doesn't open.
func (d *Decoder) Payloads(datagram []byte) [][]byte {
	var out [][]byte
	for _, pkt := range d.packets(datagram) {
		out = append(out, pkt.payload)
	}
	return out
}

// DecodeAll is Decode for every Initial packet in datagram.
func (d *Decoder) DecodeAll(datagram []byte) ([]*Initial, error) {
	packets := d.packets(datagram)
	if len(packets) == 0 {
		return nil, errUndecryptable
	}
	out := make([]*Initial, 0, len(packets))
	for _, pkt := range packets {
		initial, err := parseFrames(pkt.payload)
		if err != nil {
			return out, err
		}
		initial.PacketNumber = pkt.pn
		out = append(out, initial)
	}
	return out, nil
}

// Decode opens a client Initial packet with the keys its own Destination
// Connection ID gives, which fit the Initials a client sends before the server
// answers.
func Decode(datagram []byte) (*Initial, []byte, error) {
	return new(Decoder).Decode(datagram)
}

// FindSNI locates the server name in the TLS ClientHello that starts at the
// beginning of stream, the contiguous start of a CRYPTO stream. It reports
// false while stream is too short to tell and when the ClientHello has no
// server name.
func FindSNI(stream []byte) (Span, bool) {
	span, result := locateSNI(stream)
	return span, result == sniFound
}

// Conn wraps a connected UDP socket and re-frames the QUIC Initial packets
// written to it. Everything else passes through untouched, except that once a
// layout has split a packet, what is read has its Initial ACKs translated.
type Conn struct {
	net.Conn
	rewriter *Rewriter
}

// NewConn returns conn with strategy applied to the Initial packets written to
// it, for a socket that carries a QUIC connection from start to finish.
func NewConn(conn net.Conn, strategy Strategy) *Conn {
	return &Conn{Conn: conn, rewriter: NewRewriter(strategy)}
}

// Wrap returns conn with rewriter applied to it. Sockets that carry the same
// QUIC connection one after the other, as with port hopping, share a Rewriter.
//
// If conn gives access to its file descriptor, so does the result: a QUIC
// stack needs it to size the socket's buffers and to keep datagrams from being
// fragmented, and without it would run the whole connection on defaults.
func Wrap(conn net.Conn, rewriter *Rewriter) net.Conn {
	wrapped := &Conn{Conn: conn, rewriter: rewriter}
	if raw, ok := conn.(syscall.Conn); ok {
		return &syscallConn{Conn: wrapped, raw: raw}
	}
	return wrapped
}

type syscallConn struct {
	*Conn
	raw syscall.Conn
}

func (c *syscallConn) SyscallConn() (syscall.RawConn, error) {
	return c.raw.SyscallConn()
}

func (c *Conn) Write(b []byte) (int, error) {
	for _, datagram := range c.rewriter.Outgoing(b) {
		if _, err := c.Conn.Write(datagram); err != nil {
			return 0, err
		}
	}
	return len(b), nil
}

func (c *Conn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	if err != nil {
		return n, err
	}
	// A rewritten datagram is the size of the one that arrived unless its ACK
	// frame took a few bytes more to write; one too big for b is left as it is.
	if out := c.rewriter.Incoming(b[:n]); len(out) <= len(b) {
		n = copy(b, out)
	}
	return n, nil
}
