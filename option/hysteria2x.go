package option

import (
	"bytes"
	stdjson "encoding/json"

	O "github.com/sagernet/sing-box/option"
	E "github.com/sagernet/sing/common/exceptions"
	"github.com/sagernet/sing/common/json"

	"github.com/getlantern/lantern-box/protocol/quicinitial"
)

// Hysteria2XOutboundOptions are the stock sing-box hysteria2 outbound options
// plus Lantern's QUIC-censorship evasions. The server side is a stock hysteria2
// inbound; every evasion here is client-only.
type Hysteria2XOutboundOptions struct {
	O.Hysteria2OutboundOptions
	// PreInitialJunk sends short random UDP datagrams to the server on each new
	// UDP flow before the QUIC Initial. The GFW assumes the first datagram of a
	// flow is the Initial; when it can't parse it, it stops inspecting the flow,
	// so the real Initial (and its SNI) goes through uninspected. QUIC servers
	// drop the junk. See GFW Report, "Exposing and Circumventing SNI-based QUIC
	// Censorship of the Great Firewall of China" (USENIX Security 2025), §7.
	// In JSON it is true, for one datagram of 8 to 64 bytes, or an object that
	// sets the count and the size range.
	PreInitialJunk *PreInitialJunk `json:"pre_initial_junk,omitempty"`
	// ChromeParrot makes the QUIC handshake look like Chrome's: its transport
	// parameters, 1250-byte packets and a ClientHello in many small shuffled
	// frames. The stock outbound has it on unless disable_chrome_parrot is set.
	// Here it is off unless asked for, and disable_chrome_parrot does nothing,
	// because it costs something this outbound exists for: without it quic-go
	// cuts the server name across two datagrams, and with it the name usually
	// sits whole in one, where a censor that decrypts single packets reads it.
	ChromeParrot bool `json:"chrome_parrot,omitempty"`
	// InitialLayout re-frames the client's QUIC Initial packets: the
	// ClientHello's CRYPTO frames are split, reordered, re-encoded or preceded
	// by decoys so a censor's parser doesn't find the SNI, while the server
	// reassembles the same handshake. It is the name of a built-in layout or a
	// layout written out as a quicinitial.Spec, so a new layout can be delivered
	// as configuration. A layout this build doesn't know or understand is
	// ignored, and the Initial goes out as the QUIC stack built it. That is why
	// the layout is kept as it was written and only read when the outbound
	// starts: decoding it here would fail the whole config over a field from a
	// newer client. It can't be
	// combined with obfs, which already hides the Initial.
	InitialLayout *InitialLayout `json:"initial_layout,omitempty"`
}

// InitialLayout is a QUIC Initial layout: in JSON either a string, the name of
// a built-in layout, or an object, a quicinitial.Spec. The object is kept as
// JSON, undecoded.
type InitialLayout struct {
	Name string
	Raw  []byte
}

func (l InitialLayout) MarshalJSON() ([]byte, error) {
	if l.Name != "" || len(l.Raw) == 0 {
		return json.Marshal(l.Name)
	}
	if !stdjson.Valid(l.Raw) {
		// Nothing a reader could use, and invalid output would fail the
		// marshalling of everything around it. Strategy refuses this too.
		return json.Marshal("")
	}
	return l.Raw, nil
}

func (l *InitialLayout) UnmarshalJSON(b []byte) error {
	*l = InitialLayout{}
	if len(b) > 0 && b[0] == '"' {
		return json.Unmarshal(b, &l.Name)
	}
	// Kept compact, so that it reads back the same after being written out.
	// What can't be compacted is kept as it is: this loader takes JSON the
	// standard one doesn't, a trailing comma for one, and whether the layout
	// can be used is for Strategy to say, not for the config to fail over.
	var compact bytes.Buffer
	if err := stdjson.Compact(&compact, b); err != nil {
		l.Raw = append([]byte(nil), b...)
		return nil
	}
	l.Raw = compact.Bytes()
	return nil
}

// Strategy returns the layout as something to apply to a packet, or an error
// if this build can't apply all of it.
func (l InitialLayout) Strategy() (quicinitial.Strategy, error) {
	if l.Name != "" || len(l.Raw) == 0 {
		spec, ok := quicinitial.Named[l.Name]
		if !ok {
			return nil, E.New("unknown layout: ", l.Name)
		}
		return spec.Compile()
	}
	spec, err := quicinitial.ParseSpec(l.Raw)
	if err != nil {
		return nil, err
	}
	return spec.Compile()
}

// PreInitialJunk is the junk to send before the Initial: in JSON a boolean or
// a quicinitial.JunkSpec, whose count defaults to 1.
type PreInitialJunk quicinitial.JunkSpec

func (j PreInitialJunk) MarshalJSON() ([]byte, error) {
	if j.Count == 0 {
		// An object without a count reads back as a count of 1.
		return json.Marshal(false)
	}
	if quicinitial.JunkSpec(j) == quicinitial.DefaultJunk {
		return json.Marshal(true)
	}
	return json.Marshal(quicinitial.JunkSpec(j))
}

func (j *PreInitialJunk) UnmarshalJSON(b []byte) error {
	var enabled bool
	if json.Unmarshal(b, &enabled) == nil {
		*j = PreInitialJunk{}
		if enabled {
			*j = PreInitialJunk(quicinitial.DefaultJunk)
		}
		return nil
	}
	spec := quicinitial.JunkSpec{Count: 1}
	if err := json.Unmarshal(b, &spec); err != nil {
		return err
	}
	*j = PreInitialJunk(spec)
	return nil
}
