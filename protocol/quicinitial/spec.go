package quicinitial

import (
	"bytes"
	"cmp"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"slices"
)

// SpecVersion is the newest Spec version this package interprets. A Spec that
// asks for a newer one doesn't compile, so a client handed a layout from the
// future sends its Initial packets unchanged.
const SpecVersion = 1

// Spec describes an Initial layout as data, so a layout can be delivered in
// configuration without new code. Its JSON form is what configuration carries.
//
// A layout is made in three steps. Split cuts the packet's CRYPTO frames into
// more pieces. Order arranges the pieces. Frames then lists what the packet
// holds, front to back, with CRYPTO items taking pieces from the arranged list.
// Whatever a Spec says, every byte of CRYPTO data the packet had goes out at its
// own offset: pieces no item took are added at the end.
type Spec struct {
	// Version is the SpecVersion the layout was written for. Zero means 1.
	Version int `json:"version,omitempty"`
	// Note is free text for whoever reads the configuration.
	Note string `json:"note,omitempty"`
	// LengthSize is the size in bytes of the varint that holds the header's
	// Length field: 2, 4 or 8. Zero keeps the size the QUIC stack chose.
	LengthSize int `json:"length_size,omitempty"`
	// Split cuts the packet's CRYPTO frames. Nil leaves them as they are.
	Split *SplitSpec `json:"split,omitempty"`
	// Order arranges the CRYPTO pieces: "wire" (the default) keeps the order
	// the QUIC stack used, "ascending" and "descending" sort by stream offset,
	// "shuffle" is random per packet.
	Order string `json:"order,omitempty"`
	// Frames lists the packet's contents front to back. Empty means the
	// packet's other frames, then all CRYPTO pieces. If no item is "other", the
	// packet's other frames go first. A "new_packet" item splits the packet in
	// two there, up to four packets in all.
	Frames []FrameSpec `json:"frames,omitempty"`
	// Coalesce sends the packets a layout splits one into in a single
	// datagram, one after the other. Without it each goes in its own datagram,
	// padded to the size of the original.
	Coalesce bool `json:"coalesce,omitempty"`
}

// SplitSpec says where to cut CRYPTO frames. Both cuts can be used together.
type SplitSpec struct {
	// At cuts one frame in two: "sni_mid" in the middle of the server name, or,
	// where the packet doesn't hold the name, in the middle of its largest
	// frame.
	At string `json:"at,omitempty"`
	// Every cuts each frame into pieces of at most this many bytes.
	Every int `json:"every,omitempty"`
}

// FrameSpec is one entry of Spec.Frames. Exactly one field is set.
type FrameSpec struct {
	// Padding is a run of PADDING frames. It gets as many bytes as it asks for
	// or as the packet has left, whichever is fewer.
	Padding *RangeSpec `json:"padding,omitempty"`
	// Crypto takes CRYPTO pieces from the arranged list.
	Crypto *CryptoSpec `json:"crypto,omitempty"`
	// Decoy is a CRYPTO frame that repeats the tail of the packet's CRYPTO data
	// at its true offset, which a server takes for a retransmission. Its range
	// is the size of the repeated data, by default 16 to 128 bytes. It is left
	// out of a packet without room for the minimum.
	Decoy *RangeSpec `json:"decoy,omitempty"`
	// Other places the packet's ACK, PING and CONNECTION_CLOSE frames.
	Other bool `json:"other,omitempty"`
	// Ping is a number of PING frames to add.
	Ping int `json:"ping,omitempty"`
	// NewPacket ends the current Initial packet and starts another, which the
	// items after it fill. The server reassembles the ClientHello from all of
	// them. Each packet can be as full as the original.
	NewPacket bool `json:"new_packet,omitempty"`
	// Raw is hex for bytes to place in the payload as they are. It is how a
	// layout carries an encoding this package has no name for; what a server
	// makes of the bytes is up to whoever wrote them.
	Raw string `json:"raw,omitempty"`
}

// RangeSpec is a size in bytes: Min, or a random value from Min to Max in
// multiples of Step above Min.
type RangeSpec struct {
	Min  int `json:"min,omitempty"`
	Max  int `json:"max,omitempty"`
	Step int `json:"step,omitempty"`
}

// CryptoSpec emits CRYPTO pieces as frames. The sizes are in bytes, 1, 2, 4 or
// 8, and write a varint in a longer form than its value needs, which QUIC
// allows for a frame's fields. Zero, or a size too small for the value, means
// the shortest form.
type CryptoSpec struct {
	// Count is how many pieces to take. Zero takes all that are left.
	Count int `json:"count,omitempty"`
	// TypeSize is the size of the frame type. RFC 9000 §12.4 lets a receiver
	// refuse a type that isn't in its shortest form; quic-go accepts it.
	TypeSize int `json:"type_size,omitempty"`
	// OffsetSize is the size of the frame's Offset field.
	OffsetSize int `json:"offset_size,omitempty"`
	// LengthSize is the size of the frame's Length field.
	LengthSize int `json:"length_size,omitempty"`
}

// An item that takes every default is written true: {"crypto": true}. The
// empty object means the same but doesn't survive the configuration loaders
// that drop empty objects, sing-box's among them, and what is left, {}, is an
// item that names nothing.

func (r RangeSpec) MarshalJSON() ([]byte, error) {
	if r == (RangeSpec{}) {
		return []byte("true"), nil
	}
	type plain RangeSpec
	return json.Marshal(plain(r))
}

func (r *RangeSpec) UnmarshalJSON(b []byte) error {
	type plain RangeSpec
	return unmarshalItem(b, (*plain)(r))
}

func (c CryptoSpec) MarshalJSON() ([]byte, error) {
	if c == (CryptoSpec{}) {
		return []byte("true"), nil
	}
	type plain CryptoSpec
	return json.Marshal(plain(c))
}

func (c *CryptoSpec) UnmarshalJSON(b []byte) error {
	type plain CryptoSpec
	return unmarshalItem(b, (*plain)(c))
}

// unmarshalItem reads true as an item of defaults and anything else as the
// item's own object, in which a field it doesn't know is an error: a layout
// half understood is not the layout that was tested.
func unmarshalItem(b []byte, into any) error {
	if string(bytes.TrimSpace(b)) == "true" {
		return nil
	}
	decoder := json.NewDecoder(bytes.NewReader(b))
	decoder.DisallowUnknownFields()
	return decoder.Decode(into)
}

const (
	// maxSpecFrames and maxSpecBytes bound what a Spec from configuration can
	// make the client do for each packet.
	maxSpecFrames = 64
	maxSpecBytes  = 2048
)

func validVarintSize(size int, allowed ...int) bool {
	return size == 0 || slices.Contains(allowed, size)
}

func (r *RangeSpec) validate(what string) error {
	if r.Min < 0 || r.Max < 0 || r.Step < 0 || r.Min > maxSpecBytes || r.Max > maxSpecBytes {
		return fmt.Errorf("%s: sizes must be between 0 and %d", what, maxSpecBytes)
	}
	return nil
}

// pick returns a size from the range.
func (r *RangeSpec) pick() int {
	if r.Max <= r.Min {
		return r.Min
	}
	step := max(r.Step, 1)
	return r.Min + step*rand.IntN((r.Max-r.Min)/step+1)
}

// ParseSpec reads a Spec from JSON. A field it doesn't know is an error,
// wherever it is: a layout half understood is not the layout that was tested.
func ParseSpec(raw []byte) (Spec, error) {
	if raw = bytes.TrimSpace(raw); len(raw) == 0 || raw[0] != '{' {
		return Spec{}, errors.New("a layout is a JSON object")
	}
	var spec Spec
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&spec); err != nil {
		return Spec{}, err
	}
	if _, err := decoder.Token(); err != io.EOF {
		return Spec{}, errors.New("a layout is one JSON object, with nothing after it")
	}
	return spec, nil
}

// Compile checks the Spec and returns the Strategy it describes. It fails on
// anything it doesn't understand, including a Version newer than SpecVersion,
// so that a layout is applied whole or not at all.
func (s Spec) Compile() (Strategy, error) {
	if s.Version < 0 || s.Version > SpecVersion {
		return nil, fmt.Errorf("layout version %d is newer than this client's %d", s.Version, SpecVersion)
	}
	if !validVarintSize(s.LengthSize, 2, 4, 8) {
		return nil, fmt.Errorf("length_size %d: must be 2, 4 or 8", s.LengthSize)
	}
	if s.Split != nil {
		if s.Split.At != "" && s.Split.At != "sni_mid" {
			return nil, fmt.Errorf("split.at %q: unknown", s.Split.At)
		}
		if s.Split.Every < 0 {
			return nil, errors.New("split.every: must not be negative")
		}
	}
	switch s.Order {
	case "", "wire", "ascending", "descending", "shuffle":
	default:
		return nil, fmt.Errorf("order %q: unknown", s.Order)
	}
	if len(s.Frames) > maxSpecFrames {
		return nil, fmt.Errorf("frames: at most %d entries", maxSpecFrames)
	}
	frames := slices.Clone(s.Frames)
	if len(frames) == 0 {
		frames = []FrameSpec{{Crypto: &CryptoSpec{}}}
	}
	raw := make([][]byte, len(frames))
	hasOther := false
	packets := 1
	for i, f := range frames {
		set := 0
		if f.Padding != nil {
			set++
			if err := f.Padding.validate("padding"); err != nil {
				return nil, err
			}
		}
		if f.Crypto != nil {
			set++
			c := f.Crypto
			if c.Count < 0 || !validVarintSize(c.TypeSize, 1, 2, 4, 8) ||
				!validVarintSize(c.OffsetSize, 1, 2, 4, 8) || !validVarintSize(c.LengthSize, 1, 2, 4, 8) {
				return nil, errors.New("crypto: count must not be negative and sizes must be 1, 2, 4 or 8")
			}
		}
		if f.Decoy != nil {
			set++
			if err := f.Decoy.validate("decoy"); err != nil {
				return nil, err
			}
		}
		if f.Other {
			set++
			hasOther = true
		}
		if f.Ping != 0 {
			set++
			if f.Ping < 0 || f.Ping > maxSpecBytes {
				return nil, fmt.Errorf("ping: must be between 1 and %d", maxSpecBytes)
			}
		}
		if f.Raw != "" {
			set++
			b, err := hex.DecodeString(f.Raw)
			if err != nil || len(b) > maxSpecBytes {
				return nil, fmt.Errorf("raw: must be hex for at most %d bytes", maxSpecBytes)
			}
			raw[i] = b
		}
		if f.NewPacket {
			set++
			packets++
		}
		if set != 1 {
			return nil, fmt.Errorf("frames[%d]: must be exactly one of padding, crypto, decoy, other, ping, raw, new_packet (an item of defaults is written true, as in {\"crypto\": true})", i)
		}
	}
	if packets > maxPackets {
		return nil, fmt.Errorf("frames: at most %d packets", maxPackets)
	}
	if !hasOther {
		frames = append([]FrameSpec{{Other: true}}, frames...)
		raw = append([][]byte{nil}, raw...)
	}
	return func(p *Initial) []byte {
		if s.LengthSize != 0 {
			p.LengthSize = s.LengthSize
		}
		if len(p.Crypto) == 0 {
			if s.LengthSize != 0 {
				return Unchanged(p)
			}
			return nil
		}
		return s.layout(p, frames, raw)
	}, nil
}

func (s Spec) layout(p *Initial, frames []FrameSpec, raw [][]byte) []byte {
	pieces := s.pieces(p)
	parts := make([][]byte, len(frames))
	// packetOf says which packet each item goes in, and room how many more
	// bytes each packet can take. Coalesced packets share one datagram, so
	// they share one allowance, less the cost of each packet after the first.
	packetOf := make([]int, len(frames))
	count := 1
	for i, f := range frames {
		packetOf[i] = count - 1
		if f.NewPacket {
			count++
		}
	}
	// A longer Length field takes its extra bytes from the same allowance.
	grown := max(0, s.LengthSize-p.lengthSize)
	room := make([]int, count)
	for i := range room {
		room[i] = p.Size() + p.Room - grown
	}
	shared := s.Coalesce && count > 1
	if shared {
		room[0] -= (count - 1) * (p.Overhead + grown)
	}
	spend := func(packet, n int) {
		if shared {
			packet = 0
		}
		room[packet] -= n
	}
	left := func(packet int) int {
		if shared {
			packet = 0
		}
		return room[packet]
	}

	for i, f := range frames {
		switch {
		case f.Crypto != nil:
			n := f.Crypto.Count
			if n == 0 || n > len(pieces) {
				n = len(pieces)
			}
			for _, c := range pieces[:n] {
				parts[i] = appendCryptoSized(parts[i], c, f.Crypto)
			}
			pieces = pieces[n:]
		case f.Other:
			for _, o := range p.Other {
				parts[i] = append(parts[i], o...)
			}
		case f.Ping != 0:
			for range f.Ping {
				parts[i] = AppendPing(parts[i])
			}
		case raw[i] != nil:
			parts[i] = raw[i]
		}
		spend(packetOf[i], len(parts[i]))
	}
	var rest []byte
	for _, c := range pieces {
		rest = AppendCrypto(rest, c.Offset, c.Data)
	}
	spend(count-1, len(rest))

	// Decoys take what room the real frames leave, and padding takes what is
	// left after that, both in the order they appear.
	last := highest(p.Crypto)
	for i, f := range frames {
		if f.Decoy == nil {
			continue
		}
		size := *f.Decoy
		if size.Min == 0 && size.Max == 0 {
			size = RangeSpec{Min: minDecoy, Max: 128}
		}
		lo, hi := size.Min, size.pick()
		// The frame's header grows with the data it carries, so the largest
		// decoy that fits is found by shrinking.
		n := min(hi, len(last.Data))
		for n > 0 && cryptoFrameSize(last.End()-uint64(n), n) > left(packetOf[i]) {
			n--
		}
		if n < max(lo, 1) {
			continue
		}
		parts[i] = AppendCrypto(nil, last.End()-uint64(n), last.Data[len(last.Data)-n:])
		spend(packetOf[i], len(parts[i]))
	}
	for i := range room {
		if left(i) < 0 {
			return nil
		}
	}
	for i, f := range frames {
		if f.Padding == nil {
			continue
		}
		n := min(f.Padding.pick(), left(packetOf[i]))
		parts[i] = AppendPadding(nil, n)
		spend(packetOf[i], n)
	}
	packets := make([][]byte, count)
	for i, part := range parts {
		packets[packetOf[i]] = append(packets[packetOf[i]], part...)
	}
	packets[count-1] = append(packets[count-1], rest...)
	if count == 1 {
		return packets[0]
	}
	p.Packets, p.Coalesce = packets, s.Coalesce
	return nil
}

// pieces returns the packet's CRYPTO data cut and arranged as the Spec says.
func (s Spec) pieces(p *Initial) []Chunk {
	pieces := slices.Clone(p.Crypto)
	if s.Split != nil {
		if s.Split.At == "sni_mid" {
			pieces = splitAt(pieces, splitPoint(p))
		}
		if every := s.Split.Every; every > 0 {
			var cut []Chunk
			for _, c := range pieces {
				for len(c.Data) > every {
					cut = append(cut, Chunk{Offset: c.Offset, Data: c.Data[:every]})
					c = Chunk{Offset: c.Offset + uint64(every), Data: c.Data[every:]}
				}
				cut = append(cut, c)
			}
			pieces = cut
		}
	}
	switch s.Order {
	case "ascending":
		slices.SortFunc(pieces, func(a, b Chunk) int { return cmp.Compare(a.Offset, b.Offset) })
	case "descending":
		slices.SortFunc(pieces, func(a, b Chunk) int { return cmp.Compare(b.Offset, a.Offset) })
	case "shuffle":
		rand.Shuffle(len(pieces), func(i, j int) { pieces[i], pieces[j] = pieces[j], pieces[i] })
	}
	return pieces
}

func appendCryptoSized(b []byte, c Chunk, sizes *CryptoSpec) []byte {
	b = appendVarintSize(b, frameCrypto, sizes.TypeSize)
	b = appendVarintSize(b, c.Offset, sizes.OffsetSize)
	b = appendVarintSize(b, uint64(len(c.Data)), sizes.LengthSize)
	return append(b, c.Data...)
}
