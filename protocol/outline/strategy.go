package outline

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"slices"
	"strings"

	"golang.getoutline.org/sdk/dns"
	"golang.getoutline.org/sdk/transport"
	"golang.getoutline.org/sdk/x/configurl"
	"golang.org/x/net/dns/dnsmessage"

	"github.com/getlantern/lantern-box/option"
)

// ErrUnsupportedStrategy is returned for a strategy that isn't a chain of
// evasion strategies this outbound can run. Retrying doesn't help.
var ErrUnsupportedStrategy = errors.New("outline: unsupported strategy")

// Strategies may come from a remote server, and the registry also holds
// proxies and address overrides, which would send traffic elsewhere.
var (
	streamStrategies = []string{"disorder", "split", "tlsfrag"}
	packetStrategies = []string{"quicprelude"}
)

// DialStrategy opens a TCP connection to destination with the given strategy
// alone: no search, no fallback and no name resolution. strategy is a chain of
// disorder, split and tlsfrag config URLs; empty is a plain connection.
func (o *Outbound) DialStrategy(ctx context.Context, strategy string, destination netip.AddrPort) (net.Conn, error) {
	if err := checkStrategy(strategy, streamStrategies); err != nil {
		return nil, err
	}
	d, err := configurl.New[transport.StreamDialer](ctx, o.registry, strategy)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrUnsupportedStrategy, err)
	}
	return d.DialStream(ctx, destination.String())
}

// ListenPacketStrategy opens a UDP socket with the given strategy, whatever
// the outbound's own udp option. strategy is a chain of quicprelude config
// URLs; empty is a plain socket.
func (o *Outbound) ListenPacketStrategy(ctx context.Context, strategy string) (net.PacketConn, error) {
	if err := checkStrategy(strategy, packetStrategies); err != nil {
		return nil, err
	}
	l, err := configurl.New[transport.PacketListener](ctx, o.registry, strategy)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrUnsupportedStrategy, err)
	}
	return l.ListenPacket(ctx)
}

func checkStrategy(strategy string, allowed []string) error {
	config, err := configurl.ParseConfig(strategy)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrUnsupportedStrategy, err)
	}
	for ; config != nil; config = config.BaseConfig {
		if !slices.Contains(allowed, strings.ToLower(config.URL.Scheme)) {
			return fmt.Errorf("%w: %q", ErrUnsupportedStrategy, config.URL.Scheme)
		}
	}
	return nil
}

// LookupIPv4 resolves host over the outbound's https and tls resolvers, all at
// once, and returns the first answer with an address. It fails when the
// outbound has none.
func (o *Outbound) LookupIPv4(ctx context.Context, host string) ([]netip.Addr, error) {
	if len(o.resolvers) == 0 {
		return nil, errors.New("outline: no https or tls resolver")
	}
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
	for _, r := range o.resolvers {
		go func() {
			addrs, err := queryIPv4(ctx, r, *question)
			answers <- answer{addrs, err}
		}()
	}
	var errs []error
	for range o.resolvers {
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
			addrs = append(addrs, netip.AddrFrom4(a.A))
		}
	}
	if len(addrs) == 0 {
		return nil, errors.New("no addresses")
	}
	return addrs, nil
}

// encryptedResolvers returns a resolver over d for each https and tls entry,
// with the addresses and URLs the smart dialer gives them.
func encryptedResolvers(entries []option.DNSEntryConfig, d transport.StreamDialer) []dns.Resolver {
	var resolvers []dns.Resolver
	for _, e := range entries {
		switch {
		case e.System != nil:
		case e.HTTPS != nil && e.HTTPS.Name != "":
			addr, port := resolverAddress(e.HTTPS.Address, e.HTTPS.Name, "443")
			u := url.URL{Scheme: "https", Host: net.JoinHostPort(e.HTTPS.Name, port), Path: "/dns-query"}
			resolvers = append(resolvers, dns.NewHTTPSResolver(d, addr, u.String()))
		case e.TLS != nil && e.TLS.Name != "":
			addr, _ := resolverAddress(e.TLS.Address, e.TLS.Name, "853")
			resolvers = append(resolvers, dns.NewTLSResolver(d, addr, e.TLS.Name))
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
