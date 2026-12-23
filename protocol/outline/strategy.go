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

// maxTLSRecordLen is the largest TLS record payload. A record can't be
// fragmented at or past its end, from either side.
const maxTLSRecordLen = 1 << 14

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
			return errors.New("split without a positive length sends plain traffic")
		}
		return nil
	case "tlsfrag":
		if n, err := strconv.Atoi(link.URL.Opaque); err == nil && (n == 0 || n >= maxTLSRecordLen || n <= -maxTLSRecordLen) {
			return fmt.Errorf("tlsfrag:%d sends plain traffic", n)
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
// has an entry that splits anything.
func splits(list string) bool {
	for _, entry := range strings.Split(list, ",") {
		count, length, repeated := strings.Cut(strings.TrimSpace(entry), "*")
		if !repeated {
			count, length = "1", count
		}
		c, countErr := strconv.Atoi(count)
		l, lengthErr := strconv.ParseInt(length, 10, 64)
		if countErr == nil && lengthErr == nil && c > 0 && l > 0 {
			return true
		}
	}
	return false
}

// ErrNoEncryptedResolver means the outbound has no https or tls resolver that
// LookupIPv4 uses.
var ErrNoEncryptedResolver = errors.New("outline: no usable https or tls resolver")

// censoredResolvers are domains of public resolvers run under a censor, whose
// answers for blocked sites can be false.
var censoredResolvers = []string{"alidns.com", "doh.pub", "dot.pub", "360.cn", "yandex.net", "yandex.ru"}

// LookupIPv4 resolves host over the outbound's https and tls resolvers, all at
// once, and returns the first answer with public addresses. It skips resolvers
// that answer falsely for blocked sites, and returns ErrNoEncryptedResolver when
// no other is left.
func (o *Outbound) LookupIPv4(ctx context.Context, host string) ([]netip.Addr, error) {
	if len(o.resolvers) == 0 {
		return nil, ErrNoEncryptedResolver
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
			addr := netip.AddrFrom4(a.A)
			if !addr.IsGlobalUnicast() || addr.IsPrivate() {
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

func isCensoredResolver(name string) bool {
	name = strings.ToLower(strings.TrimSuffix(name, "."))
	return slices.ContainsFunc(censoredResolvers, func(domain string) bool {
		return name == domain || strings.HasSuffix(name, "."+domain)
	})
}

// encryptedResolvers skips censoredResolvers, and an entry that also names the system resolver, which
// the smart dialer would use instead. Default ports and the DoH path must match
// the smart dialer's.
func encryptedResolvers(entries []option.DNSEntryConfig, d transport.StreamDialer) []dns.Resolver {
	var resolvers []dns.Resolver
	for _, e := range entries {
		switch {
		case e.System != nil:
		case e.HTTPS != nil && isCensoredResolver(e.HTTPS.Name), e.TLS != nil && isCensoredResolver(e.TLS.Name):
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
