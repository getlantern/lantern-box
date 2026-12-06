package quicinitial

import "encoding/binary"

type sniResult int

const (
	sniNeedMore sniResult = iota
	sniFound
	sniAbsent
)

// locateSNI finds the server name in the TLS ClientHello that starts at the
// beginning of stream, which may be cut short. The returned Span covers the
// bytes of the host name itself.
func locateSNI(stream []byte) (Span, sniResult) {
	r := reader{b: stream}
	typ, ok := r.uint(1)
	if !ok {
		return Span{}, sniNeedMore
	}
	if typ != 1 { // not a ClientHello
		return Span{}, sniAbsent
	}
	// Handshake length, then legacy_version and random.
	if !r.skip(3 + 2 + 32) {
		return Span{}, sniNeedMore
	}
	// legacy_session_id, cipher_suites, legacy_compression_methods.
	for _, lenSize := range []int{1, 2, 1} {
		n, ok := r.uint(lenSize)
		if !ok || !r.skip(n) {
			return Span{}, sniNeedMore
		}
	}
	extensionsLen, ok := r.uint(2)
	if !ok {
		return Span{}, sniNeedMore
	}
	end := r.pos + extensionsLen
	for r.pos < end {
		extType, ok := r.uint(2)
		if !ok {
			return Span{}, sniNeedMore
		}
		extLen, ok := r.uint(2)
		if !ok {
			return Span{}, sniNeedMore
		}
		if extType != 0 { // not server_name
			if !r.skip(extLen) {
				return Span{}, sniNeedMore
			}
			continue
		}
		// server_name_list length, name_type, then the host name's length.
		if !r.skip(2 + 1) {
			return Span{}, sniNeedMore
		}
		nameLen, ok := r.uint(2)
		if !ok {
			return Span{}, sniNeedMore
		}
		// The name's position is known even if its bytes haven't arrived yet.
		return Span{Start: uint64(r.pos), End: uint64(r.pos + nameLen)}, sniFound
	}
	return Span{}, sniAbsent
}

type reader struct {
	b   []byte
	pos int
}

func (r *reader) skip(n int) bool {
	if n < 0 || len(r.b)-r.pos < n {
		return false
	}
	r.pos += n
	return true
}

func (r *reader) uint(size int) (int, bool) {
	if len(r.b)-r.pos < size {
		return 0, false
	}
	var buf [4]byte
	copy(buf[4-size:], r.b[r.pos:r.pos+size])
	r.pos += size
	return int(binary.BigEndian.Uint32(buf[:])), true
}
