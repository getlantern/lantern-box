package clientcontext

import (
	"github.com/sagernet/sing/common/buf"
	"github.com/sagernet/sing/common/bufio"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
)

// CreatePacketBatchReadWaiter passes batch reads through to the connection
// beneath, when it can give them, so a relay can read a burst of packets at
// once and write it out in one batch. Batches are filtered as ReadPacket
// filters each packet, and a first packet held back by readInfo is returned
// first.
func (c *readPacketConn) CreatePacketBatchReadWaiter() (N.PacketBatchReadWaiter, bool) {
	if c.readErr != nil {
		return nil, false
	}
	under := c.PacketConn
	cached, isCached := under.(*bufio.CachedPacketConn)
	if isCached {
		// A CachedPacketConn hides the reader beneath it until its packet is
		// taken; this reader takes the packet itself on its first read.
		under = cached.PacketConn
	}
	reader, ok := bufio.CreatePacketBatchReadWaiter(under)
	if !ok {
		return nil, false
	}
	return &readPacketBatchReader{conn: c, reader: reader, cached: cached}, true
}

type readPacketBatchReader struct {
	conn    *readPacketConn
	reader  N.PacketBatchReadWaiter
	cached  *bufio.CachedPacketConn
	options N.ReadWaitOptions
}

func (r *readPacketBatchReader) InitializeReadWaiter(options N.ReadWaitOptions) (needCopy bool) {
	r.options = options
	return r.reader.InitializeReadWaiter(options)
}

func (r *readPacketBatchReader) WaitReadPackets() ([]*buf.Buffer, []M.Socksaddr, error) {
	if r.cached != nil {
		packet := r.cached.ReadCachedPacket()
		r.cached = nil
		if packet != nil {
			// Copy leaves the rear headroom free rather than reserved, as
			// sing's own cached-packet copy does, so there is nothing for
			// PostReturn to give back.
			buffer := r.options.Copy(packet.Buffer)
			destination := packet.Destination
			N.PutPacketBuffer(packet)
			return []*buf.Buffer{buffer}, []M.Socksaddr{destination}, nil
		}
	}
	for {
		buffers, destinations, err := r.reader.WaitReadPackets()
		if err != nil {
			return nil, nil, err
		}
		kept := 0
		for i, buffer := range buffers {
			if marker, _ := matchMarker(buffer.Bytes()); marker != "" {
				r.conn.lateFrame()
				buffer.Release()
				continue
			}
			buffers[kept], destinations[kept] = buffer, destinations[i]
			kept++
		}
		if kept > 0 {
			return buffers[:kept], destinations[:kept], nil
		}
	}
}
