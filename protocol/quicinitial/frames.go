package quicinitial

import (
	"errors"
)

// The frame types a client's Initial packet can carry (RFC 9000 §12.4).
const (
	framePadding         = 0x00
	framePing            = 0x01
	frameAck             = 0x02
	frameAckECN          = 0x03
	frameCrypto          = 0x06
	frameConnectionClose = 0x1c
)

var errMalformed = errors.New("malformed frame")

// Chunk is the content of one CRYPTO frame: Data belongs at Offset in the
// Initial CRYPTO stream, which carries the TLS ClientHello.
type Chunk struct {
	Offset uint64
	Data   []byte
}

// End returns the stream offset one past the chunk's last byte.
func (c Chunk) End() uint64 { return c.Offset + uint64(len(c.Data)) }

// Span is a half-open range of offsets in the CRYPTO stream.
type Span struct {
	Start, End uint64
}

// Empty reports whether the span covers nothing, which is how an unknown
// location is represented.
func (s Span) Empty() bool { return s.End <= s.Start }

// Initial is what one client Initial packet carries, in the terms a Strategy
// works with.
type Initial struct {
	// PacketNumber is the packet's number. Retransmissions carry new numbers.
	PacketNumber uint64
	// Crypto holds the packet's CRYPTO frames in wire order.
	Crypto []Chunk
	// Other holds the packet's remaining frames other than PADDING, each
	// encoded as it was on the wire: PING, ACK and CONNECTION_CLOSE.
	Other [][]byte
	// Padding is the number of PADDING bytes the packet had. A layout can
	// spend them anywhere; whatever it leaves unused is added back at the end.
	Padding int
	// Room is how many bytes the payload may grow beyond its original size.
	// A layout that needs more is discarded and the packet is sent unchanged.
	Room int
	// SNI is where the bytes of the server name sit in the CRYPTO stream, or an
	// empty Span when the ClientHello seen so far doesn't reveal it.
	SNI Span
	// LengthSize, if a layout sets it to 2, 4 or 8, is the size in bytes of the
	// varint that encodes the header's Length field. Zero keeps the original.
	LengthSize int
	// Overhead is what each packet costs beyond its payload: its header and
	// authentication tag. A layout that coalesces packets pays it for each
	// packet after the first.
	Overhead int
	// Packets, if a layout sets it, splits the packet in several: each entry
	// is the payload of one Initial packet, sent in this order, and the
	// layout's return value is ignored. The server puts the CRYPTO stream back
	// together from all of them. Each payload may be as large as one packet's.
	Packets [][]byte
	// Coalesce sends the Packets in one datagram, one after the other, where
	// otherwise each gets a datagram of its own. Together they must then fit
	// the original packet's size plus Room, less Overhead for each extra one.
	Coalesce bool

	// lengthSize is the size of the Length field the packet arrived with.
	lengthSize int
}

// Size returns the size of the packet's original payload: its frames and its
// padding.
func (p *Initial) Size() int {
	size := p.Padding
	for _, c := range p.Crypto {
		size += cryptoFrameSize(c.Offset, len(c.Data))
	}
	for _, f := range p.Other {
		size += len(f)
	}
	return size
}

// parseFrames splits an Initial packet's payload into its frames. Like quic-go
// it reads a frame's type as a varint of any length, so it follows a layout
// that writes types in a longer form than they need.
func parseFrames(payload []byte) (*Initial, error) {
	p := &Initial{}
	for len(payload) > 0 {
		typ, typeLen, err := readVarint(payload)
		if err != nil {
			return nil, err
		}
		switch typ {
		case framePadding:
			p.Padding += typeLen
			payload = payload[typeLen:]
		case framePing:
			p.Other = append(p.Other, payload[:typeLen])
			payload = payload[typeLen:]
		case frameCrypto:
			offset, n, err := readVarint(payload[typeLen:])
			if err != nil {
				return nil, err
			}
			pos := typeLen + n
			length, n, err := readVarint(payload[pos:])
			if err != nil {
				return nil, err
			}
			pos += n
			if length > uint64(len(payload)-pos) {
				return nil, errMalformed
			}
			p.Crypto = append(p.Crypto, Chunk{Offset: offset, Data: payload[pos : pos+int(length)]})
			payload = payload[pos+int(length):]
		case frameAck, frameAckECN:
			n, err := ackFrameLen(payload, typeLen, typ == frameAckECN)
			if err != nil {
				return nil, err
			}
			p.Other = append(p.Other, payload[:n])
			payload = payload[n:]
		case frameConnectionClose:
			n, err := connectionCloseLen(payload, typeLen)
			if err != nil {
				return nil, err
			}
			p.Other = append(p.Other, payload[:n])
			payload = payload[n:]
		default:
			return nil, errMalformed
		}
	}
	return p, nil
}

func ackFrameLen(b []byte, typeLen int, ecn bool) (int, error) {
	pos := typeLen
	var fields [4]uint64 // largest acknowledged, delay, range count, first range
	for i := range fields {
		v, n, err := readVarint(b[pos:])
		if err != nil {
			return 0, err
		}
		fields[i] = v
		pos += n
	}
	varints := fields[2] * 2
	if ecn {
		varints += 3
	}
	for range varints {
		_, n, err := readVarint(b[pos:])
		if err != nil {
			return 0, err
		}
		pos += n
	}
	return pos, nil
}

func connectionCloseLen(b []byte, typeLen int) (int, error) {
	pos := typeLen
	var reasonLen uint64
	for range 3 { // error code, frame type, reason phrase length
		v, n, err := readVarint(b[pos:])
		if err != nil {
			return 0, err
		}
		reasonLen = v
		pos += n
	}
	if reasonLen > uint64(len(b)-pos) {
		return 0, errMalformed
	}
	return pos + int(reasonLen), nil
}

// AppendCrypto appends a CRYPTO frame carrying data at the given stream offset.
func AppendCrypto(b []byte, offset uint64, data []byte) []byte {
	b = append(b, frameCrypto)
	b = AppendVarint(b, offset)
	b = AppendVarint(b, uint64(len(data)))
	return append(b, data...)
}

// AppendCryptoWide is AppendCrypto with the offset and length written as
// varints of offsetSize and lengthSize bytes (1, 2, 4 or 8) even when a
// shorter encoding would hold them. QUIC allows the longer forms.
func AppendCryptoWide(b []byte, offset uint64, data []byte, offsetSize, lengthSize int) []byte {
	b = append(b, frameCrypto)
	b = appendVarintSize(b, offset, offsetSize)
	b = appendVarintSize(b, uint64(len(data)), lengthSize)
	return append(b, data...)
}

// AppendPadding appends n PADDING frames, which are single zero bytes.
func AppendPadding(b []byte, n int) []byte {
	for range n {
		b = append(b, framePadding)
	}
	return b
}

// AppendPing appends a PING frame.
func AppendPing(b []byte) []byte {
	return append(b, framePing)
}

func cryptoFrameSize(offset uint64, dataLen int) int {
	return 1 + varintLen(offset) + varintLen(uint64(dataLen)) + dataLen
}

func varintLen(v uint64) int {
	switch {
	case v < 1<<6:
		return 1
	case v < 1<<14:
		return 2
	case v < 1<<30:
		return 4
	default:
		return 8
	}
}

// AppendVarint appends v in QUIC's variable-length integer encoding, using the
// shortest form.
func AppendVarint(b []byte, v uint64) []byte {
	return appendVarintSize(b, v, varintLen(v))
}

// appendVarintSize appends v as a varint of exactly size bytes. A size too
// small for v, or not one of 1, 2, 4 and 8, falls back to the shortest form.
func appendVarintSize(b []byte, v uint64, size int) []byte {
	if size < varintLen(v) {
		size = varintLen(v)
	}
	switch size {
	case 1:
		return append(b, byte(v))
	case 2:
		return append(b, 0x40|byte(v>>8), byte(v))
	case 4:
		return append(b, 0x80|byte(v>>24), byte(v>>16), byte(v>>8), byte(v))
	case 8:
		return append(b, 0xc0|byte(v>>56), byte(v>>48), byte(v>>40), byte(v>>32),
			byte(v>>24), byte(v>>16), byte(v>>8), byte(v))
	default:
		return AppendVarint(b, v)
	}
}

func readVarint(b []byte) (v uint64, n int, err error) {
	if len(b) == 0 {
		return 0, 0, errMalformed
	}
	n = 1 << (b[0] >> 6)
	if len(b) < n {
		return 0, 0, errMalformed
	}
	v = uint64(b[0] & 0x3f)
	for i := 1; i < n; i++ {
		v = v<<8 | uint64(b[i])
	}
	return v, n, nil
}
