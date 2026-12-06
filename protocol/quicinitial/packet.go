// Package quicinitial re-frames the QUIC Initial packets a client sends, so the
// TLS ClientHello they carry is laid out in a way censors' parsers mishandle.
//
// Initial packets are encrypted with keys derived from the connection ID in
// their own header (RFC 9001 §5.2), so anyone on the path can read them, and a
// wrapper around the client's socket can take one apart, rearrange its frames
// and seal it again. The CRYPTO stream the server reassembles is unchanged, so
// the handshake completes as usual against an unmodified server.
//
// The package uses only the standard library, so the evaluation harness that
// evolves strategies can vendor it as is.
package quicinitial

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/sha256"
	"encoding/binary"
	"errors"
)

const (
	version1 = 0x00000001

	// maxConnIDLen is the longest connection ID QUIC v1 allows.
	maxConnIDLen = 20
	// hpSampleLen and hpSampleOffset locate the header protection sample
	// relative to the start of the packet number field (RFC 9001 §5.4.2).
	hpSampleLen    = 16
	hpSampleOffset = 4
	aeadOverhead   = 16
)

// saltV1 is the QUIC v1 Initial salt (RFC 9001 §5.2).
var saltV1 = []byte{
	0x38, 0x76, 0x2c, 0xf7, 0xf5, 0x59, 0x34, 0xb3, 0x4d, 0x17,
	0x9a, 0xe6, 0xa4, 0xc8, 0x0c, 0xad, 0xcc, 0xbb, 0x7f, 0x0a,
}

var errNotInitial = errors.New("not a QUIC v1 Initial packet")

// keys are one side's Initial packet protection keys.
type keys struct {
	aead cipher.AEAD
	hp   cipher.Block
	iv   [12]byte
}

// deriveKeys returns the Initial keys of both sides of the connection whose
// first Initial packet carried dcid as its Destination Connection ID.
func deriveKeys(dcid []byte) (client, server *keys, err error) {
	initial, err := hkdf.Extract(sha256.New, dcid, saltV1)
	if err != nil {
		return nil, nil, err
	}
	if client, err = deriveSide(initial, "client in"); err != nil {
		return nil, nil, err
	}
	if server, err = deriveSide(initial, "server in"); err != nil {
		return nil, nil, err
	}
	return client, server, nil
}

func deriveClientKeys(dcid []byte) (*keys, error) {
	client, _, err := deriveKeys(dcid)
	return client, err
}

func deriveSide(initial []byte, label string) (*keys, error) {
	secret, err := expandLabel(initial, label, sha256.Size)
	if err != nil {
		return nil, err
	}
	key, err := expandLabel(secret, "quic key", 16)
	if err != nil {
		return nil, err
	}
	iv, err := expandLabel(secret, "quic iv", 12)
	if err != nil {
		return nil, err
	}
	hp, err := expandLabel(secret, "quic hp", 16)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	hpBlock, err := aes.NewCipher(hp)
	if err != nil {
		return nil, err
	}
	k := &keys{aead: aead, hp: hpBlock}
	copy(k.iv[:], iv)
	return k, nil
}

// expandLabel is TLS 1.3's HKDF-Expand-Label with an empty context.
func expandLabel(secret []byte, label string, length int) ([]byte, error) {
	full := "tls13 " + label
	info := make([]byte, 0, 4+len(full))
	info = binary.BigEndian.AppendUint16(info, uint16(length))
	info = append(info, byte(len(full)))
	info = append(info, full...)
	info = append(info, 0)
	return hkdf.Expand(sha256.New, secret, string(info), length)
}

func (k *keys) nonce(pn uint64) []byte {
	nonce := make([]byte, len(k.iv))
	copy(nonce, k.iv[:])
	var pnBytes [8]byte
	binary.BigEndian.PutUint64(pnBytes[:], pn)
	for i := range pnBytes {
		nonce[len(nonce)-8+i] ^= pnBytes[i]
	}
	return nonce
}

func (k *keys) mask(sample []byte) [5]byte {
	var block [aes.BlockSize]byte
	k.hp.Encrypt(block[:], sample)
	return [5]byte(block[:5])
}

// header describes where the fields of a long-header Initial packet sit in a
// datagram.
type header struct {
	dcid []byte
	// lengthOffset and lengthSize locate the Length field's varint.
	lengthOffset int
	lengthSize   int
	// pnOffset is where the packet number starts, and end is one past the
	// packet's last byte: a datagram can carry more packets after it.
	pnOffset int
	end      int
}

// parseHeader reads the unprotected part of a QUIC v1 Initial packet's header
// from the start of b.
func parseHeader(b []byte) (header, error) {
	var h header
	// Long header, fixed bit set, type Initial (0b00).
	if len(b) < 7 || b[0]&0xf0 != 0xc0 || binary.BigEndian.Uint32(b[1:5]) != version1 {
		return h, errNotInitial
	}
	off := 5
	dcidLen := int(b[off])
	off++
	if dcidLen > maxConnIDLen || len(b) < off+dcidLen+1 {
		return h, errNotInitial
	}
	h.dcid = b[off : off+dcidLen]
	off += dcidLen
	scidLen := int(b[off])
	off++
	if scidLen > maxConnIDLen || len(b) < off+scidLen {
		return h, errNotInitial
	}
	off += scidLen
	tokenLen, n, err := readVarint(b[off:])
	if err != nil || tokenLen > uint64(len(b)) {
		return h, errNotInitial
	}
	off += n + int(tokenLen)
	if off > len(b) {
		return h, errNotInitial
	}
	length, n, err := readVarint(b[off:])
	if err != nil || length > uint64(len(b)) {
		return h, errNotInitial
	}
	h.lengthOffset, h.lengthSize = off, n
	h.pnOffset = off + n
	h.end = h.pnOffset + int(length)
	if h.end > len(b) || h.end < h.pnOffset+hpSampleOffset+hpSampleLen {
		return h, errNotInitial
	}
	return h, nil
}

// packet is a decrypted Initial packet.
type packet struct {
	header
	firstByte byte
	pn        uint64
	pnLen     int
	payload   []byte
}

// open removes header and packet protection from the Initial packet at the
// start of b. It does not modify b.
func (k *keys) open(b []byte, h header) (*packet, error) {
	sample := b[h.pnOffset+hpSampleOffset : h.pnOffset+hpSampleOffset+hpSampleLen]
	mask := k.mask(sample)
	first := b[0] ^ mask[0]&0x0f
	pnLen := int(first&0x03) + 1
	aad := make([]byte, h.pnOffset+pnLen)
	copy(aad, b[:h.pnOffset+pnLen])
	aad[0] = first
	var pn uint64
	for i := range pnLen {
		aad[h.pnOffset+i] ^= mask[1+i]
		pn = pn<<8 | uint64(aad[h.pnOffset+i])
	}
	// The packet number is truncated on the wire. A client's Initial packet
	// numbers start at 0 and stay far below what even one byte holds, so the
	// truncated value is the full one; if it ever isn't, Open fails and the
	// caller leaves the packet alone.
	payload, err := k.aead.Open(nil, k.nonce(pn), b[h.pnOffset+pnLen:h.end], aad)
	if err != nil {
		return nil, err
	}
	return &packet{header: h, firstByte: first, pn: pn, pnLen: pnLen, payload: payload}, nil
}

// seal builds a protected Initial packet with the header fields of p (taken
// from original, the datagram p was opened from) and the given payload.
// lengthSize is the size of the Length varint to write: 2, 4 or 8.
func (k *keys) seal(original []byte, p *packet, payload []byte, lengthSize int) []byte {
	length := uint64(p.pnLen + len(payload) + aeadOverhead)
	out := make([]byte, 0, p.lengthOffset+lengthSize+int(length))
	out = append(out, original[:p.lengthOffset]...)
	out[0] = p.firstByte
	out = appendVarintSize(out, length, lengthSize)
	pnOffset := len(out)
	for i := p.pnLen - 1; i >= 0; i-- {
		out = append(out, byte(p.pn>>(8*i)))
	}
	out = k.aead.Seal(out, k.nonce(p.pn), payload, out)
	mask := k.mask(out[pnOffset+hpSampleOffset : pnOffset+hpSampleOffset+hpSampleLen])
	out[0] ^= mask[0] & 0x0f
	for i := range p.pnLen {
		out[pnOffset+i] ^= mask[1+i]
	}
	return out
}
