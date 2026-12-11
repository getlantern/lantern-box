package protocol_test

import (
	"slices"
	"testing"

	"github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing/common/json"

	box "github.com/getlantern/lantern-box"
	"github.com/getlantern/lantern-box/constant"
	lboption "github.com/getlantern/lantern-box/option"
	"github.com/getlantern/lantern-box/protocol"
)

// TestTwiddle2IsRegistered checks twiddle2 through the paths a real config
// takes: advertised to lantern-cloud, and decoded from JSON, start_shaping
// included, by the registries a box is built with.
func TestTwiddle2IsRegistered(t *testing.T) {
	if !slices.Contains(protocol.SupportedProtocols(), constant.TypeTwiddle2) {
		t.Fatalf("protocol.SupportedProtocols() does not include %q", constant.TypeTwiddle2)
	}
	opts, err := json.UnmarshalExtendedContext[option.Options](box.BaseContext(), []byte(`{
		"inbounds": [{"type": "twiddle2", "tag": "in", "ticket_key": "00", "start_shaping": "sizes"}],
		"outbounds": [{"type": "twiddle2", "tag": "out", "start_shaping": "schedule"}]
	}`))
	if err != nil {
		t.Fatal(err)
	}
	in, ok := opts.Inbounds[0].Options.(*lboption.TwiddleInboundOptions)
	if !ok || in.StartShaping != "sizes" {
		t.Fatalf("inbound decoded as %#v", opts.Inbounds[0].Options)
	}
	out, ok := opts.Outbounds[0].Options.(*lboption.TwiddleOutboundOptions)
	if !ok || out.StartShaping != "schedule" {
		t.Fatalf("outbound decoded as %#v", opts.Outbounds[0].Options)
	}
}
