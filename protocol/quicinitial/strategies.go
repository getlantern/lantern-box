package quicinitial

import (
	"cmp"
	"slices"
)

// The built-in layouts are ports of QUIC Initial layouts that CircumVolve
// (Zohaib et al., ACM CCS 2026) found to pass SNI-filtering censors. CircumVolve
// forges a whole Initial and needs only one reply from a lenient server. These
// re-frame a real client's Initial and keep to what a strict server accepts, so
// each differs from its original where the original would end the handshake.
//
// Each is a Spec, the same data a layout delivered in configuration is, so a
// new finding needs a new Spec and not new code.
var Named = map[string]Spec{
	// CircumVolve's "simple splitting": the packet opens with a long run of
	// PADDING, and the ClientHello is cut in the middle of the server name, so
	// no single frame holds the name. The frames after the first carry their
	// offset in a longer varint than it needs. The original pads with 200 to
	// 324 bytes in steps of 4.
	"padded_split": {
		Split: &SplitSpec{At: "sni_mid"},
		Frames: []FrameSpec{
			{Padding: &RangeSpec{Min: 200, Max: 324, Step: 4}},
			{Other: true},
			{Crypto: &CryptoSpec{Count: 1}},
			{Crypto: &CryptoSpec{OffsetSize: 4}},
		},
	},
	// CircumVolve's "bogus CRYPTO frame", which passed Pakistan's filter: the
	// first CRYPTO frame is not the start of the ClientHello, PADDING follows,
	// and the real CRYPTO data comes last. The original's decoy is 128 zero
	// bytes at offset 4096. A server keeps data at an offset the stream never
	// reaches, and quic-go fails the handshake over the leftover when the
	// Initial keys are dropped, so the decoy here repeats real data instead.
	"decoy_crypto": {
		Frames: []FrameSpec{
			{Decoy: &RangeSpec{Min: minDecoy, Max: 128}},
			{Padding: &RangeSpec{Min: 400}},
			{Other: true},
			{Crypto: &CryptoSpec{}},
		},
	},
	// The two layouts above combined: the ClientHello is cut in the middle of
	// the server name and sent last piece first, with PADDING after the first
	// frame.
	"reversed_split": {
		Split: &SplitSpec{At: "sni_mid"},
		Order: "descending",
		Frames: []FrameSpec{
			{Crypto: &CryptoSpec{Count: 1}},
			{Padding: &RangeSpec{Min: 64, Max: 127}},
			{Other: true},
			{Crypto: &CryptoSpec{}},
		},
	},
	// The part of CircumVolve's "reserved bits" layout a strict server accepts:
	// the header's Length field as an 8-byte varint. The original also sets the
	// header's reserved bits, which a server must treat as a protocol violation
	// once it has decrypted the packet (RFC 9000 §17.2).
	"long_length": {LengthSize: 8},
	// Found by a CircumVolve run over these layouts: every CRYPTO frame's type
	// as the two-byte varint 0x40 0x06. quic-go reads a frame type as a varint
	// of any length, while a parser that looks for the byte 0x06, or insists on
	// the shortest encoding as RFC 9000 §12.4 lets a receiver do, can't follow
	// the packet.
	"long_frame_type": {
		Frames: []FrameSpec{{Crypto: &CryptoSpec{TypeSize: 2}}},
	},
}

// Strategies holds the compiled form of every layout in Named.
var Strategies = func() map[string]Strategy {
	out := make(map[string]Strategy, len(Named))
	for name, spec := range Named {
		strategy, err := spec.Compile()
		if err != nil {
			panic("quicinitial: built-in layout " + name + ": " + err.Error())
		}
		out[name] = strategy
	}
	return out
}()

// Unchanged re-encodes the packet's frames in their original order of kinds:
// the other frames, then CRYPTO, then padding. It is the starting point for
// new strategies and a control for tests.
func Unchanged(p *Initial) []byte {
	var body []byte
	for _, f := range p.Other {
		body = append(body, f...)
	}
	for _, c := range p.Crypto {
		body = AppendCrypto(body, c.Offset, c.Data)
	}
	return body
}

// minDecoy is the shortest decoy worth sending: enough bytes that the frame
// can't be taken for padding or a stray PING.
const minDecoy = 16

// highest returns the chunk that reaches furthest into the stream.
func highest(chunks []Chunk) Chunk {
	return slices.MaxFunc(chunks, func(a, b Chunk) int { return cmp.Compare(a.End(), b.End()) })
}

// budget returns how many bytes of padding a layout whose frames take
// frameBytes can add: the packet's original padding plus its room to grow, less
// what the frames now cost beyond their original encoding. It is negative when
// the frames alone don't fit.
func budget(p *Initial, frameBytes int) int {
	return p.Size() + p.Room - frameBytes
}

// splitPoint picks the stream offset to cut the ClientHello at: the middle of
// the server name when this packet carries it, otherwise the middle of the
// packet's largest CRYPTO frame.
func splitPoint(p *Initial) uint64 {
	if !p.SNI.Empty() {
		mid := p.SNI.Start + (p.SNI.End-p.SNI.Start)/2
		for _, c := range p.Crypto {
			if c.Offset < mid && mid < c.End() {
				return mid
			}
		}
	}
	largest := p.Crypto[0]
	for _, c := range p.Crypto[1:] {
		if len(c.Data) > len(largest.Data) {
			largest = c
		}
	}
	return largest.Offset + uint64(len(largest.Data)/2)
}

// splitAt returns chunks with the one that contains stream offset at cut in two
// there. Chunks that don't contain it are returned as they are.
func splitAt(chunks []Chunk, at uint64) []Chunk {
	out := make([]Chunk, 0, len(chunks)+1)
	for _, c := range chunks {
		if c.Offset < at && at < c.End() {
			cut := int(at - c.Offset)
			out = append(out, Chunk{Offset: c.Offset, Data: c.Data[:cut]}, Chunk{Offset: at, Data: c.Data[cut:]})
			continue
		}
		out = append(out, c)
	}
	return out
}
