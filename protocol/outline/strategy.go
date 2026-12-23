package outline

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/sagernet/sing/common/metadata"
	"golang.getoutline.org/sdk/dns"
	"golang.getoutline.org/sdk/transport"
	"golang.getoutline.org/sdk/x/configurl"
	"golang.org/x/net/dns/dnsmessage"

	"github.com/getlantern/lantern-box/option"
)

// ErrUnsupportedStrategy means a strategy is malformed or not allowed for the
// method it was passed to. It is permanent for that strategy.
var ErrUnsupportedStrategy = errors.New("outline: unsupported strategy")

// maxPreludeLength is the largest UDP payload an Ethernet MTU carries over
// IPv4. The sockets don't fragment, so a longer prelude fails to send, and the
// packet behind it with it.
const maxPreludeLength = 1472

// maxFirstCut is the furthest into the ClientHello a strategy may cut it first.
// A cut past its end changes nothing, and crypto/tls's is about 1500 bytes.
const maxFirstCut = 999

// DialStrategy opens a TCP connection to destination with the given strategy
// alone, with no search or fallback. strategy is a chain of split and tlsfrag
// config URLs, which may start with a disorder one; empty is a plain
// connection.
func (o *Outbound) DialStrategy(ctx context.Context, strategy string, destination netip.AddrPort) (net.Conn, error) {
	if err := checkStrategy(strategy, checkStreamStrategy); err != nil {
		return nil, err
	}
	d, err := configurl.New[transport.StreamDialer](ctx, o.registry, strategy)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrUnsupportedStrategy, err)
	}
	return d.DialStream(ctx, destination.String())
}

// ListenPacketStrategy opens a UDP socket for reaching destination with the
// given strategy, whatever the outbound's own udp option. strategy is one
// quicprelude config URL; empty is a plain socket.
func (o *Outbound) ListenPacketStrategy(ctx context.Context, strategy string, destination netip.AddrPort) (net.PacketConn, error) {
	if err := checkStrategy(strategy, checkPacketStrategy); err != nil {
		return nil, err
	}
	l, err := configurl.New[transport.PacketListener](ctx, o.registry, strategy)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrUnsupportedStrategy, err)
	}
	return l.ListenPacket(contextWithDestination(ctx, metadata.SocksaddrFromNetIP(destination)))
}

// checkStrategy checks every link of strategy with check. Strategies may come
// from a remote server, and the config URL registry also holds proxies and
// address overrides, which would send traffic elsewhere.
func checkStrategy(strategy string, check func(link *configurl.Config, alone bool) error) error {
	config, err := configurl.ParseConfig(strategy)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrUnsupportedStrategy, err)
	}
	alone := config == nil || config.BaseConfig == nil
	for ; config != nil; config = config.BaseConfig {
		if err := check(config, alone); err != nil {
			return fmt.Errorf("%w: %w", ErrUnsupportedStrategy, err)
		}
	}
	return nil
}

func checkStreamStrategy(link *configurl.Config, alone bool) error {
	switch link.URL.Scheme {
	case "split":
		if !splits(link.URL.Opaque) {
			return fmt.Errorf("split:%s doesn't cut the ClientHello's first %d bytes", link.URL.Opaque, maxFirstCut)
		}
		return nil
	case "tlsfrag":
		if n, err := strconv.Atoi(link.URL.Opaque); err == nil && (n == 0 || n > maxFirstCut || n < -maxFirstCut) {
			return fmt.Errorf("tlsfrag:%d may not cut the ClientHello", n)
		}
		return nil
	case "disorder":
		if link.BaseConfig != nil {
			return errors.New("disorder needs the socket, which a strategy before it hides")
		}
		// Its number is how many writes to let through first, and alone it gets
		// the ClientHello in the first.
		if n, err := strconv.Atoi(link.URL.Opaque); err == nil && (n < 0 || alone && n > 0) {
			return fmt.Errorf("disorder:%d sends the ClientHello as plain traffic", n)
		}
		return nil
	}
	return fmt.Errorf("%q isn't a TCP strategy", link.URL.Scheme)
}

func checkPacketStrategy(link *configurl.Config, _ bool) error {
	if link.URL.Scheme != "quicprelude" {
		return fmt.Errorf("%q isn't a UDP strategy", link.URL.Scheme)
	}
	if link.BaseConfig != nil {
		return errors.New("a chain of preludes multiplies them")
	}
	values, err := url.ParseQuery(link.URL.Opaque)
	if err != nil {
		return err
	}
	for name, options := range values {
		for _, option := range options {
			n, err := strconv.Atoi(option)
			if err != nil {
				continue
			}
			switch strings.ToLower(name) {
			case "count":
				if n == 0 {
					return errors.New("quicprelude with count=0 sends plain traffic")
				}
			case "length":
				if n > maxPreludeLength {
					return fmt.Errorf("prelude length %d is over %d", n, maxPreludeLength)
				}
			}
		}
	}
	return nil
}

// splits reports whether a split strategy's list, of lengths or count*length,
// makes its first cut within maxFirstCut. Entries of zero are skipped.
func splits(list string) bool {
	for _, entry := range strings.Split(list, ",") {
		count, length, repeated := strings.Cut(strings.TrimSpace(entry), "*")
		if !repeated {
			count, length = "1", count
		}
		c, countErr := strconv.Atoi(count)
		l, lengthErr := strconv.ParseInt(length, 10, 64)
		if countErr == nil && lengthErr == nil && c > 0 && l > 0 {
			return l <= maxFirstCut
		}
	}
	return false
}

// ErrNoEncryptedResolver means the outbound has no https or tls resolver fit
// for a lookup.
var ErrNoEncryptedResolver = errors.New("outline: no usable https or tls resolver")

// censoredResolvers are public resolvers run under a censor, whose answers for
// blocked sites can be false: their domains, and the addresses they also have
// certificates for.
var censoredResolvers = []string{
	"alidns.com", "223.5.5.5", "223.6.6.6",
	"doh.pub", "dot.pub", "1.12.12.12", "120.53.53.53",
	"360.cn", "yandex.net", "yandex.ru", "77.88.8.8", "77.88.8.1",
}

// encryptedResolver is one of the outbound's https or tls resolvers.
type encryptedResolver struct {
	dns.Resolver
	// censored resolvers are the ones in censoredResolvers.
	censored bool
}

// LookupIPv4 resolves host over the outbound's https and tls resolvers, all at
// once, and returns the first answer with public addresses. When host may be
// blocked, it skips resolvers that can answer falsely for it. It returns
// ErrNoEncryptedResolver when there is no resolver to ask.
func (o *Outbound) LookupIPv4(ctx context.Context, host string, mayBeBlocked bool) ([]netip.Addr, error) {
	question, err := dns.NewQuestion(host, dnsmessage.TypeA)
	if err != nil {
		return nil, fmt.Errorf("outline: lookup %q: %w", host, err)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	type answer struct {
		addrs []netip.Addr
		err   error
	}
	answers := make(chan answer, len(o.resolvers))
	asked := 0
	for _, r := range o.resolvers {
		if mayBeBlocked && r.censored {
			continue
		}
		asked++
		go func() {
			addrs, err := queryIPv4(ctx, r, *question)
			answers <- answer{addrs, err}
		}()
	}
	if asked == 0 {
		return nil, ErrNoEncryptedResolver
	}
	var errs []error
	for range asked {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case a := <-answers:
			if a.err == nil {
				return a.addrs, nil
			}
			errs = append(errs, a.err)
		}
	}
	return nil, fmt.Errorf("outline: lookup %q: %w", host, errors.Join(errs...))
}

// nonPublicIPv4 are IANA's special-purpose blocks that aren't globally
// reachable, plus multicast.
var nonPublicIPv4 = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("127.0.0.0/8"),
	netip.MustParsePrefix("169.254.0.0/16"),
	netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.168.0.0/16"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("224.0.0.0/4"),
	netip.MustParsePrefix("240.0.0.0/4"),
}

func isPublic(addr netip.Addr) bool {
	return !slices.ContainsFunc(nonPublicIPv4, func(p netip.Prefix) bool { return p.Contains(addr) })
}

func queryIPv4(ctx context.Context, r dns.Resolver, question dnsmessage.Question) ([]netip.Addr, error) {
	response, err := r.Query(ctx, question)
	if err != nil {
		return nil, err
	}
	if response.RCode != dnsmessage.RCodeSuccess {
		return nil, fmt.Errorf("response code %v", response.RCode)
	}
	var addrs []netip.Addr
	for _, rr := range response.Answers {
		if a, ok := rr.Body.(*dnsmessage.AResource); ok {
			addr := netip.AddrFrom4(a.A)
			if !isPublic(addr) {
				return nil, fmt.Errorf("address %v isn't public", addr)
			}
			addrs = append(addrs, addr)
		}
	}
	if len(addrs) == 0 {
		return nil, errors.New("no addresses")
	}
	return addrs, nil
}

func isCensoredResolver(name, hostPort string) bool {
	host, _, _ := net.SplitHostPort(hostPort)
	name = strings.ToLower(strings.TrimSuffix(name, "."))
	return slices.ContainsFunc(censoredResolvers, func(resolver string) bool {
		return name == resolver || host == resolver || strings.HasSuffix(name, "."+resolver)
	})
}

// encryptedResolvers skips an entry that also names the system resolver, which
// the smart dialer would use instead. Default ports and the DoH path must match
// the smart dialer's.
func encryptedResolvers(entries []option.DNSEntryConfig, d transport.StreamDialer) []encryptedResolver {
	var resolvers []encryptedResolver
	for _, e := range entries {
		switch {
		case e.System != nil:
		case e.HTTPS != nil && e.HTTPS.Name != "":
			addr, port := resolverAddress(e.HTTPS.Address, e.HTTPS.Name, "443")
			u := url.URL{Scheme: "https", Host: net.JoinHostPort(e.HTTPS.Name, port), Path: "/dns-query"}
			resolvers = append(resolvers, encryptedResolver{dns.NewHTTPSResolver(d, addr, u.String()), isCensoredResolver(e.HTTPS.Name, addr)})
		case e.TLS != nil && e.TLS.Name != "":
			addr, _ := resolverAddress(e.TLS.Address, e.TLS.Name, "853")
			resolvers = append(resolvers, encryptedResolver{dns.NewTLSResolver(d, addr, e.TLS.Name), isCensoredResolver(e.TLS.Name, addr)})
		}
	}
	return resolvers
}

func resolverAddress(address, name, defaultPort string) (hostPort, port string) {
	if address == "" {
		address = name
	}
	if _, port, err := net.SplitHostPort(address); err == nil {
		return address, port
	}
	return net.JoinHostPort(address, defaultPort), defaultPort
}
