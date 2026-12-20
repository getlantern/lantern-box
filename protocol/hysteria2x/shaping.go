package hysteria2x

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/getlantern/glamour"
	sbOption "github.com/sagernet/sing-box/option"

	"github.com/getlantern/lantern-box/constant"
	"github.com/getlantern/lantern-box/option"
	lbglamour "github.com/getlantern/lantern-box/protocol/glamour"
)

// shaping is the glamour program an outbound's shaping option asks for,
// with its key. A nil prog means the outbound doesn't shape with glamour;
// pre_initial_junk keeps its own path (junkDialer).
type shaping struct {
	prog *glamour.Program
	key  []byte
}

// compileShaping compiles the program the shaping option asks for, and
// refuses what a hysteria2x outbound against a stock hysteria2 inbound
// can't run.
func compileShaping(options option.Hysteria2XOutboundOptions) (shaping, error) {
	if options.Shaping == nil {
		return shaping{}, nil
	}
	if options.PreInitialJunk {
		return shaping{}, errors.New("pre_initial_junk and shaping are exclusive: pre_initial_junk is glamour's pre-initial-junk spec, so add its prelude to the shaping spec instead")
	}
	prog, err := lbglamour.CompileSpec(options.Shaping.Spec)
	if err != nil {
		return shaping{}, err
	}
	key, err := lbglamour.DecodeKey(options.Shaping.Key)
	if err != nil {
		return shaping{}, err
	}
	switch prog.Class() {
	case glamour.ClientOnly:
	case glamour.StockCompatible:
		// The spec does the stock obfs itself, which the server's obfs
		// undoes; the outbound's own would apply it a second time.
		if options.Obfs != nil {
			return shaping{}, errors.New("a stock_compatible spec does the obfs itself: remove obfs from the outbound")
		}
	default:
		return shaping{}, fmt.Errorf("spec class %s needs a server running the spec, and hysteria2x has only the stock hysteria2 inbound: use a client_only or stock_compatible spec", prog.Class())
	}
	// Under the outbound's obfs, glamour sees obfuscated datagrams, so an
	// Initial rewrite would never fire.
	if options.Obfs != nil {
		rewrites, err := rewritesInitials(prog)
		if err != nil {
			return shaping{}, err
		}
		if rewrites {
			return shaping{}, errors.New("spec rewrites Initials, which never happens under the outbound's obfs: remove obfs, or the spec's initial section and quic.initial rules")
		}
	}
	if prog.HasStream() || prog.HasTLSRules() || prog.HasDNSRules() {
		return shaping{}, errors.New("spec has a stream section, tls.client_hello rules or dns.query rules, which hysteria2x doesn't run: it shapes QUIC datagrams only")
	}
	// The inbound's knobs are for the server, so the client leaves them;
	// the initial packet size and PMTUD are applied (quicOptions).
	t := prog.Transport(false)
	t.InitialPacketSize, t.DisablePathMTUDiscovery = 0, false
	t.IgnoreClientBandwidth, t.UDPTimeout = glamour.OptUnset, 0
	if t != (glamour.Transport{}) {
		return shaping{}, errors.New("spec's transport knobs are unsupported by hysteria2x, apart from quic.initial_packet_size and quic.disable_path_mtu_discovery")
	}
	// A flow derives the spec's keys, so a missing key fails here, not on
	// the first dial.
	if _, err := prog.NewFlow(glamour.Env{Key: key, Role: glamour.RoleClient}); err != nil {
		return shaping{}, err
	}
	return shaping{prog: prog, key: key}, nil
}

// rewritesInitials reports whether prog rewrites the client's Initials,
// with an initial section or quic.initial rules.
func rewritesInitials(prog *glamour.Program) (bool, error) {
	if slices.Contains(prog.Uses(), "quic.initial") {
		return true, nil
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(prog.CanonicalJSON(), &top); err != nil {
		return false, fmt.Errorf("reading the compiled spec: %w", err)
	}
	_, ok := top["initial"]
	return ok, nil
}

// CheckOptions validates the shaping of every hysteria2x outbound in
// options and returns the first that fails. A box still starts with a bad
// one, with that outbound disabled; a config check uses this to refuse it
// instead.
func CheckOptions(options sbOption.Options) error {
	for _, ob := range options.Outbounds {
		if ob.Type != constant.TypeHysteria2X {
			continue
		}
		o, ok := ob.Options.(*option.Hysteria2XOutboundOptions)
		if !ok {
			continue
		}
		if _, err := compileShaping(*o); err != nil {
			return fmt.Errorf("outbound %s: %w", ob.Tag, err)
		}
	}
	return nil
}
