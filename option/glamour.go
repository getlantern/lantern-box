package option

import "github.com/sagernet/sing-box/option"

// GlamourOutboundOptions configure a glamour outbound: a TCP dialer that
// shapes the TLS ClientHello another outbound writes through it, or, with a
// spec that has a stream section, frames that outbound's whole stream. Other
// outbounds use it by setting `detour` to its tag.
type GlamourOutboundOptions struct {
	option.DialerOptions
	// Spec is a glamour spec with tls.client_hello rules or a stream
	// section, as a JSON string. It is a string, not an object, because
	// sing-box re-encodes an outbound's options and drops empty objects on
	// the way, which would change a spec such as {"duplicate": {}} or
	// {"random": {}}.
	Spec string `json:"spec"`
	// Key is the spec's key, base64 (standard encoding). A stream spec
	// needs it, and the glamour inbound serving the route must hold the
	// same one.
	Key string `json:"key,omitempty"`
}

// GlamourInboundOptions configure a glamour inbound: the server side of a
// spec's stream section. It classifies each connection from its opening,
// splices one that isn't a client's to the masquerade, and hands the inner
// stream of one that is to the inbound named in `detour`, which must accept
// injected TCP connections (shadowsocks, vless, trojan and the like).
//
// Each key, and each state directory, belongs to one glamour inbound: its
// replay cache must see every opening the key's clients send. Keys are
// compared by the stream key the spec derives from them, so two that
// derive the same one are a duplicate, as are two inbounds that differ
// only in classify.epoch_s. One inbound
// listening on "::" serves IPv4 and IPv6 alike; serving more ports with
// one key is left for later.
type GlamourInboundOptions struct {
	option.ListenOptions
	// Spec is a glamour spec with a stream section, as a JSON string.
	Spec string `json:"spec"`
	// Key is the spec's key, base64 (standard encoding), as the clients'
	// glamour outbound holds it.
	Key string `json:"key"`
	// StateDir holds the stream server's replay cache, so it survives a
	// restart. It must be durable: on a volume that outlives the process
	// and the container, and no other glamour inbound's, through any
	// symlink. A path that can't be resolved yet, as when a parent can't be
	// searched, is claimed under its spelling alone, so an alias of it on
	// another inbound is caught only once it resolves, on a retry, which
	// logs the conflict and keeps splicing.
	StateDir string `json:"state_dir"`
	// Masquerade takes every connection the inbound doesn't serve.
	Masquerade GlamourMasqueradeOptions `json:"masquerade"`
}

// GlamourMasqueradeOptions say where a glamour inbound splices the
// connections it doesn't serve.
type GlamourMasqueradeOptions struct {
	// Mode is "dial" (the default), which relays over an ordinary
	// connection to one of Upstreams, or "transparent" (Linux,
	// CAP_NET_ADMIN), which dials Upstream from the peer's own address
	// and port.
	Mode string `json:"mode,omitempty"`
	// Upstreams are the real services, host:port, for "dial". Each peer
	// goes to one of them, chosen by its IPv4 address or IPv6 /64.
	Upstreams []string `json:"upstreams,omitempty"`
	// Seed keys the choice among Upstreams, base64 (standard encoding), for
	// "dial". Empty draws one per start, so a peer may meet another
	// upstream after a restart.
	Seed string `json:"seed,omitempty"`
	// Upstream is the node, host:port, for "transparent".
	Upstream string `json:"upstream,omitempty"`
	// Mark is the nonzero socket mark (SO_MARK) the host's routing matches
	// to bring the node's replies back, for "transparent".
	Mark int `json:"mark,omitempty"`
}
