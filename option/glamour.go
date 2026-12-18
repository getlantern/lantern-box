package option

import "github.com/sagernet/sing-box/option"

// GlamourOutboundOptions configure a glamour outbound: a TCP dialer that
// shapes the TLS ClientHello another outbound writes through it. Other
// outbounds use it by setting `detour` to its tag.
type GlamourOutboundOptions struct {
	option.DialerOptions
	// Spec is a glamour spec with tls.client_hello rules, as a JSON string.
	// It is a string, not an object, because sing-box re-encodes an
	// outbound's options and drops empty objects on the way, which would
	// change a spec such as {"duplicate": {}} or {"random": {}}.
	Spec string `json:"spec"`
}
