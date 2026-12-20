package option

import O "github.com/sagernet/sing-box/option"

// Hysteria2XOutboundOptions are the stock sing-box hysteria2 outbound options
// plus Lantern's QUIC-censorship evasions. The server side is a stock hysteria2
// inbound; every evasion here is client-only.
type Hysteria2XOutboundOptions struct {
	O.Hysteria2OutboundOptions
	// PreInitialJunk sends one short random UDP datagram to the server on each
	// new UDP flow before the QUIC Initial. The GFW assumes the first datagram of
	// a flow is the Initial; when it can't parse it, it stops inspecting the flow,
	// so the real Initial (and its SNI) goes through uninspected. QUIC servers
	// drop the junk. See GFW Report, "Exposing and Circumventing SNI-based QUIC
	// Censorship of the Great Firewall of China" (USENIX Security 2025), §7.
	//
	// It can't be set together with Shaping: glamour's pre-initial-junk spec
	// (glamour DESIGN §4.1) sends the same junk, so a spec adds its prelude.
	PreInitialJunk bool `json:"pre_initial_junk,omitempty"`
	// Shaping shapes the QUIC datagrams with a glamour spec, given as a
	// JSON string; empty means no shaping. It also sets QUIC's Initial size
	// from the spec and turns path MTU discovery off. The server is a
	// stock hysteria2 inbound, so the spec must be client_only, or
	// stock_compatible with the inbound's own obfs undoing it.
	//
	// It and ShapingKey are flat strings, not an object, because sing-box
	// drops empty objects as it decodes and re-encodes options, which
	// would turn a config whose spec went missing into an unshaped one.
	Shaping string `json:"shaping,omitempty"`
	// ShapingKey is the spec's key, base64 (standard encoding), for a spec
	// that needs one. It is an error without Shaping.
	ShapingKey string `json:"shaping_key,omitempty"`
}
