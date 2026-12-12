package option

import "github.com/sagernet/sing-box/option"

// TwiddleInboundOptions configures the twiddle egress.
//
// twiddle answers a harvested Chrome ClientHello with a synthesised ServerHello
// and then carries an AEAD tunnel framed as TLS application_data. It cannot
// complete a genuine TLS handshake, so MasqueradeUpstream is load-bearing rather
// than optional: every connection that fails to authenticate is forwarded there
// verbatim, and that forwarding is the whole of its probe resistance.
type TwiddleInboundOptions struct {
	option.ListenOptions

	// TicketKey is the server's long-term ticket-encryption key, 32 bytes
	// hex-encoded. Clients never hold it; they hold only tickets it issued.
	// Each inbound needs its own: inbounds do not share replay protection,
	// so a ticket seen by one would be accepted again by another with the
	// same key.
	TicketKey string `json:"ticket_key"`

	// MasqueradeUpstream is the real cover site unauthenticated connections are
	// forwarded to, as host:port. Without it, an active prober gets a
	// distinguishing reply and the transport is trivially confirmed.
	MasqueradeUpstream string `json:"masquerade_upstream"`

	// TicketMaxAge bounds how long an issued ticket stays valid, as a Go
	// duration. Empty uses twiddle's default (24h). The check is never skipped.
	TicketMaxAge string `json:"ticket_max_age,omitempty"`

	// CoverHost is the impersonated identity. Cipher, binder length, ticket
	// length, ServerHello extension order and opening-flight sizes all come
	// from the tuned or default CoverProfile for this DNS hostname. Empty means the host of
	// MasqueradeUpstream. When MasqueradeUpstream uses a DNS name, the two must
	// match; an explicit cover is reserved for upstream IP addresses.
	CoverHost string `json:"cover_host,omitempty"`

	// StartShaping is twiddle2's start-shaping mode, which both ends must
	// share: "schedule" (the default) draws the sizes and directions of a
	// connection's first packets after the opening from a model of real TLS,
	// and both ends take turns on it, which adds a few round trips to a new
	// tunnel; "sizes" draws only the sizes of the packets each end sends, at
	// the cost of padding alone, and matches real TLS much less closely.
	// twiddle rejects it.
	StartShaping string `json:"start_shaping,omitempty"`

	// TmuxMaxStreams bounds the streams and UDP flows one tmux client may
	// hold open on a tunnel at once; opens past it are refused with a reset.
	// 0 uses the default, 1024; -1 removes the bound. yamux tunnels are not
	// affected.
	TmuxMaxStreams int `json:"tmux_max_streams,omitempty"`
}

// TwiddleOutboundOptions configures the twiddle client.
type TwiddleOutboundOptions struct {
	option.DialerOptions
	option.ServerOptions

	// Ticket is the provisioned ticket, base64. Replaced automatically by the
	// one the egress issues in each connection's flight.
	Ticket string `json:"ticket"`

	// FullTicket is the full-handshake companion to Ticket, base64, minted over
	// the same client and psk at the same instant.
	//
	// Without it this client is RESUMPTION-ONLY: every opening it emits carries
	// pre_shared_key, and only about 4% of real browsing connections do, so it
	// sits permanently in a rare bucket. See the twiddle module's
	// docs/full-handshake-carrier.md.
	//
	// Optional, and absence degrades rather than fails, because provisioning
	// gained this field after clients were already deployed with ticket and psk
	// alone.
	FullTicket string `json:"full_ticket,omitempty"`

	// PSK is the pre-shared key paired with Ticket, 32 bytes hex-encoded. The
	// same psk backs FullTicket.
	PSK string `json:"psk"`

	// CoverSNI is the DNS hostname this egress masquerades as (see
	// twiddle.CoverFor). It must agree with the egress's
	// masquerade_upstream.
	CoverSNI string `json:"cover_sni"`

	// HelloPool carries a pool of harvested ClientHellos inline: one hex-encoded
	// record per line. This is the config-delivered tier -- it beats the pool
	// compiled into the twiddle module, which is a snapshot of one Chrome version
	// and ages into a positive signal, but it loses to HelloPoolDevicePath.
	HelloPool string `json:"hello_pool,omitempty"`

	// HelloPoolPath is a config-written pool file, in the same form as
	// HelloPool. It ranks in the same tier and takes precedence within it, so a
	// config fetcher may deliver hellos either way.
	HelloPoolPath string `json:"hello_pool_path,omitempty"`

	// HelloPoolDevicePath is a pool tapped from this device's OWN outbound TLS
	// traffic, and it outranks both of the above.
	//
	// It is the only source that cannot go stale: by construction it holds what
	// the browser installed on this device emits right now, with this device's
	// Chrome version and field-trial state. Every other source is somebody
	// else's snapshot -- the twiddle module's built-in pool already reproduces no
	// Chrome that exists, having been captured before Chrome dropped
	// server_padding (0x12e0) and added 0xca34.
	//
	// Whatever writes this file MUST pass each hello through twiddle.Sanitize
	// first. A tapped hello names a site the user actually visited, and a
	// resumption hello also carries that site's session ticket.
	HelloPoolDevicePath string `json:"hello_pool_device_path,omitempty"`

	// DisableFullHandshake turns off the full-handshake opening even when
	// everything needed for it is present.
	//
	// It exists as a kill switch that costs no release. The opening shape is
	// the most censor-visible thing this transport does, and if a full-handshake
	// opening ever turns out to be the more detectable of the two in some
	// region, the reaction should be a config push rather than a rebuild --
	// the same reasoning that keeps the hello pool as data.
	DisableFullHandshake bool `json:"disable_full_handshake,omitempty"`

	ConnectTimeout string `json:"connect_timeout,omitempty"`

	// StartShaping is twiddle2's start-shaping mode, which both ends must
	// share: "schedule" (the default) draws the sizes and directions of a
	// connection's first packets after the opening from a model of real TLS,
	// and both ends take turns on it, which adds a few round trips to a new
	// tunnel; "sizes" draws only the sizes of the packets each end sends, at
	// the cost of padding alone, and matches real TLS much less closely.
	// twiddle rejects it.
	StartShaping string `json:"start_shaping,omitempty"`

	// Mux is the multiplexer the tunnel carries: "yamux", the default, which
	// every egress speaks, or "tmux", twiddle's own, which costs an egress
	// less CPU per byte and carries UDP as datagrams rather than over a
	// stream. An egress tells the two apart from a tunnel's first byte, so
	// one serves both. With "tmux", the outbound's first tunnel waits for
	// the egress to answer in kind; an egress from before tmux rejects it,
	// and the outbound then uses yamux for the rest of its life. Both twiddle
	// and twiddle2 take it.
	Mux string `json:"mux,omitempty"`
}
