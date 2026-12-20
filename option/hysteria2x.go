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
	// Shaping shapes the QUIC datagrams with a glamour spec. It also sets
	// QUIC's Initial size from the spec and turns path MTU discovery off.
	Shaping *Hysteria2XShapingOptions `json:"shaping,omitempty"`
}

// Hysteria2XShapingOptions are a glamour spec and its key, shaped the way
// the glamour outbound takes them. The server is a stock hysteria2 inbound,
// so the spec must be client_only, or stock_compatible with the inbound's
// own obfs undoing it.
type Hysteria2XShapingOptions struct {
	// Spec is a glamour spec, as a JSON string, for the same reason as
	// GlamourOutboundOptions.Spec.
	Spec string `json:"spec"`
	// Key is the spec's key, base64 (standard encoding), for a spec that
	// needs one.
	Key string `json:"key,omitempty"`
}
