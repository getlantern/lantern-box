package clientcontext

import (
	"cmp"

	"github.com/sagernet/sing/common"
)

// Reasons a connection carries no ClientInfo, as returned by [MissingReason].
const (
	// MissingNoFrame means the stream or flow did not begin with a frame.
	MissingNoFrame = "no_frame"
	// MissingEmpty means the frame held the zero ClientInfo.
	MissingEmpty = "empty"
	// MissingTimeout means a stream's opening was still undecided at the read
	// deadline. Packet flows are never given this reason.
	MissingTimeout = "timeout"
	// MissingOther covers failed reads, malformed frames, failed acks, and
	// connections no Manager wrapped.
	MissingOther = "other"
)

type missingInfo struct {
	reason      string
	onLateFrame func()
}

func (m *missingInfo) missing() *missingInfo { return m }

func (m *missingInfo) lateFrame() {
	if fn := m.onLateFrame; fn != nil {
		m.onLateFrame = nil
		fn()
	}
}

type missingInfoCarrier interface {
	missing() *missingInfo
}

// MissingReason returns why conn carries no ClientInfo. It is meaningful only
// before conn is read, and when [InfoFromConn] reports false for conn.
func MissingReason(conn any) string {
	carrier, ok := common.Cast[missingInfoCarrier](conn)
	if !ok {
		return MissingOther
	}
	return cmp.Or(carrier.missing().reason, MissingOther)
}

// OnLateFrame arranges for fn to be called, at most once, when a client-info
// frame arrives too late to identify conn: at the start of a stream that timed
// out, or after a packet flow's first datagram. It must be called before conn
// is read, and does nothing if no Manager wrapped conn.
func OnLateFrame(conn any, fn func()) {
	if carrier, ok := common.Cast[missingInfoCarrier](conn); ok {
		carrier.missing().onLateFrame = fn
	}
}
