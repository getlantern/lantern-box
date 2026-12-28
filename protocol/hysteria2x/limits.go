package hysteria2x

import (
	"fmt"
	"time"

	sbOption "github.com/sagernet/sing-box/option"
)

// The ranges hysteria's own server accepts for its QUIC limits
// (apernet/hysteria core/server/config.go).
const (
	minReceiveWindow     = 16384
	minIdleTimeout       = 4 * time.Second
	maxIdleTimeout       = 120 * time.Second
	minConcurrentStreams = 8
)

// checkInboundLimits reports the first QUIC limit of a hysteria2 inbound
// that is out of range. The inbound is the server of a hysteria2x outbound,
// and these limits are what one client connection can make it hold:
// stream_receive_window and connection_receive_window are the upload bytes
// it buffers for one flow and for all of a connection's flows while their
// destinations don't read, and max_concurrent_streams is the flows a
// connection has open at once. An unset limit, or zero, keeps sing-quic's
// default: 8 MiB, 20 MiB and no stream limit.
//
// hysteria recommends a stream to connection window ratio of 2:5, so that
// one or two stalled flows don't use up the connection's window and stall
// the rest; only a connection window below the stream window, which leaves
// the stream window without effect, is refused, and only when both are set.
func checkInboundLimits(o *sbOption.Hysteria2InboundOptions) error {
	stream, conn := o.StreamReceiveWindow.Value(), o.ConnectionReceiveWindow.Value()
	if stream != 0 && stream < minReceiveWindow {
		return fmt.Errorf("stream_receive_window %d: must be at least %d", stream, minReceiveWindow)
	}
	if conn != 0 && conn < minReceiveWindow {
		return fmt.Errorf("connection_receive_window %d: must be at least %d", conn, minReceiveWindow)
	}
	if stream != 0 && conn != 0 && conn < stream {
		return fmt.Errorf("connection_receive_window %d is below stream_receive_window %d", conn, stream)
	}
	// sing-quic ignores a negative limit, which would leave streams unlimited.
	if n := o.MaxConcurrentStreams; n != 0 && n < minConcurrentStreams {
		return fmt.Errorf("max_concurrent_streams %d: must be at least %d", n, minConcurrentStreams)
	}
	if d := o.IdleTimeout.Build(); d != 0 && (d < minIdleTimeout || d > maxIdleTimeout) {
		return fmt.Errorf("idle_timeout %s: must be between %s and %s", d, minIdleTimeout, maxIdleTimeout)
	}
	return nil
}
