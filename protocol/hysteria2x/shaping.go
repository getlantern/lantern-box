package hysteria2x

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/getlantern/glamour"
	sbOption "github.com/sagernet/sing-box/option"
	sjson "github.com/sagernet/sing/common/json"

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
	// obfsOverhead is what the outbound's own obfs adds to each datagram
	// above glamour, and explicitSize says the spec sets QUIC's initial
	// packet size itself (quicOptions).
	obfsOverhead int
	explicitSize bool
}

// salamanderOverhead is the salt sing-quic's Salamander puts before each
// datagram, the only obfs hysteria2x takes.
const salamanderOverhead = 8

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
	facts, err := readSpec(prog)
	if err != nil {
		return shaping{}, err
	}
	// Under the outbound's obfs, glamour sees obfuscated datagrams, so
	// nothing that looks for a QUIC Initial or ClientHello in them would
	// ever fire.
	if options.Obfs != nil && facts.needsQUICHeader(prog) {
		return shaping{}, errors.New("spec rewrites Initials or injects on a ClientHello, which never happens under the outbound's obfs, since glamour sees obfuscated datagrams: remove obfs, or the spec's initial section, quic.initial rules, client_hello preludes and client_hello predicates")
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
	sh := shaping{prog: prog, key: key, explicitSize: facts.explicitSize}
	if options.Obfs != nil {
		sh.obfsOverhead = salamanderOverhead
	}
	return sh, nil
}

// specFacts are what the outbound needs to know about a compiled spec that
// Program doesn't say.
type specFacts struct {
	initial            bool // an initial section
	clientHelloPrelude bool // a prelude with when: client_hello
	explicitSize       bool // transport.quic.initial_packet_size
}

// readSpec reads specFacts from prog's canonical JSON, which has its defs
// expanded.
func readSpec(prog *glamour.Program) (specFacts, error) {
	var spec struct {
		Initial json.RawMessage `json:"initial"`
		Prelude []struct {
			When json.RawMessage `json:"when"`
		} `json:"prelude"`
		Transport struct {
			QUIC struct {
				InitialPacketSize json.RawMessage `json:"initial_packet_size"`
			} `json:"quic"`
		} `json:"transport"`
	}
	if err := json.Unmarshal(prog.CanonicalJSON(), &spec); err != nil {
		return specFacts{}, fmt.Errorf("reading the compiled spec: %w", err)
	}
	f := specFacts{
		initial:      present(spec.Initial),
		explicitSize: present(spec.Transport.QUIC.InitialPacketSize),
	}
	for _, p := range spec.Prelude {
		var when string
		if json.Unmarshal(p.When, &when) == nil && when == "client_hello" {
			f.clientHelloPrelude = true
		}
	}
	return f, nil
}

// needsQUICHeader reports whether the spec does anything that has to read
// a QUIC header: an Initial rewrite, or an injection on a ClientHello.
func (f specFacts) needsQUICHeader(prog *glamour.Program) bool {
	uses := prog.Uses()
	return f.initial || f.clientHelloPrelude ||
		slices.Contains(uses, "quic.initial") || slices.Contains(uses, "client_hello")
}

func present(raw json.RawMessage) bool {
	return len(raw) > 0 && string(raw) != "null"
}

// RestoreEmptyShaping marks, in options decoded from raw, each hysteria2x
// outbound whose raw config has a shaping object that decoding lost.
// sing-box drops empty objects as it decodes an outbound's options, so
// "shaping": {} would otherwise read as no shaping at all, and the
// outbound would run unshaped; marked, it fails as a missing spec. A
// config read without this, as box.New takes options already decoded,
// still loses it.
func RestoreEmptyShaping(raw []byte, options *sbOption.Options) error {
	cfg, err := sjson.UnmarshalExtended[struct {
		Outbounds []struct {
			Type    string          `json:"type"`
			Shaping json.RawMessage `json:"shaping"`
		} `json:"outbounds"`
	}](raw)
	if err != nil {
		return err
	}
	if len(cfg.Outbounds) != len(options.Outbounds) {
		return fmt.Errorf("config has %d outbounds, its options %d", len(cfg.Outbounds), len(options.Outbounds))
	}
	for i, ob := range cfg.Outbounds {
		if ob.Type != constant.TypeHysteria2X || !present(ob.Shaping) {
			continue
		}
		o, ok := options.Outbounds[i].Options.(*option.Hysteria2XOutboundOptions)
		if ok && o.Shaping == nil {
			o.Shaping = &option.Hysteria2XShapingOptions{}
		}
	}
	return nil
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
