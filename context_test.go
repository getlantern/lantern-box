package box

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/miekg/dns"
	"github.com/sagernet/sing-box/adapter"
	C "github.com/sagernet/sing-box/constant"
	"github.com/sagernet/sing-box/experimental/libbox"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-box/option"
	tun "github.com/sagernet/sing-tun"
	"github.com/sagernet/sing/common/control"
	"github.com/sagernet/sing/common/json"
	"github.com/sagernet/sing/service"
	"github.com/sagernet/sing/service/filemanager"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/getlantern/lantern-box/constant"
)

type stubLocalDNSTransport struct{ exchanges chan struct{} }

func (stubLocalDNSTransport) Raw() bool                                            { return true }
func (stubLocalDNSTransport) Lookup(*libbox.ExchangeContext, string, string) error { return nil }
func (s stubLocalDNSTransport) Exchange(*libbox.ExchangeContext, []byte) error {
	s.exchanges <- struct{}{}
	return nil
}

type stubPlatform struct{ transport libbox.LocalDNSTransport }

func (p stubPlatform) LocalDNSTransport() libbox.LocalDNSTransport { return p.transport }

type ctxKey struct{}

// stubNetworkManager stands in for the network manager box.New registers
// before it creates DNS transports. On darwin and windows the local
// transport's system DNS config reads one from the context without checking
// for nil, while the dialer it also builds works without one. So the stub
// answers as no network manager would: no interface monitor, the default
// interface finder and options, and no extra socket control.
type stubNetworkManager struct{ adapter.NetworkManager }

func (stubNetworkManager) InterfaceMonitor() tun.DefaultInterfaceMonitor { return nil }
func (stubNetworkManager) InterfaceFinder() control.InterfaceFinder {
	return control.NewDefaultInterfaceFinder()
}
func (stubNetworkManager) DefaultOptions() adapter.NetworkOptions   { return adapter.NetworkOptions{} }
func (stubNetworkManager) AutoDetectInterface() bool                { return false }
func (stubNetworkManager) AutoDetectInterfaceFunc() control.Func    { return nil }
func (stubNetworkManager) ProtectFunc() control.Func                { return nil }
func (stubNetworkManager) AutoRedirectOutputMarkFunc() control.Func { return nil }

// localTransport creates the "local" DNS server from ctx's registry. For
// sing-box's own *local.Transport on darwin and windows, ctx must carry a
// network manager, as localTransportType adds.
func localTransport(t *testing.T, ctx context.Context) adapter.DNSTransport {
	t.Helper()
	registry := service.FromContext[adapter.DNSTransportRegistry](ctx)
	require.NotNil(t, registry)
	transport, err := registry.CreateDNSTransport(ctx, log.NewNOPFactory().NewLogger("dns"), "local", C.DNSTypeLocal, &option.LocalDNSServerOptions{})
	require.NoError(t, err)
	return transport
}

// localTransportType builds sing-box's *local.Transport with a stub network
// manager, which only that transport needs.
func localTransportType(t *testing.T, ctx context.Context) string {
	t.Helper()
	ctx = service.ContextWith[adapter.NetworkManager](ctx, stubNetworkManager{})
	return fmt.Sprintf("%T", localTransport(t, ctx))
}

func TestContextWithDNSTransport(t *testing.T) {
	parent := context.WithValue(context.Background(), ctxKey{}, "parent")

	t.Run("platform transport", func(t *testing.T) {
		stub := stubLocalDNSTransport{exchanges: make(chan struct{}, 1)}
		ctx := ContextWithDNSTransport(parent, stubPlatform{transport: stub})
		assert.Equal(t, "parent", ctx.Value(ctxKey{}))
		assert.Nil(t, service.FromContext[filemanager.Manager](ctx))
		transport := localTransport(t, ctx)
		assert.Equal(t, "*libbox.platformTransport", fmt.Sprintf("%T", transport))
		// Built with no network manager. Were the stub to leak in, this would
		// panic, since the stub doesn't implement DefaultNetworkInterface.
		env, ok := transport.(adapter.DNSTransportWithEnvironment)
		require.True(t, ok)
		assert.Nil(t, env.Environment())

		query := new(dns.Msg)
		query.SetQuestion("example.com.", dns.TypeA)
		exchangeCtx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		_, err := transport.Exchange(exchangeCtx, query)
		require.NoError(t, err)
		select {
		case <-stub.exchanges:
		default:
			t.Fatal("platform DNS transport was not called")
		}
	})
	t.Run("platform without transport", func(t *testing.T) {
		ctx := ContextWithDNSTransport(parent, stubPlatform{})
		assert.Equal(t, "*local.Transport", localTransportType(t, ctx))
	})
	t.Run("no platform", func(t *testing.T) {
		ctx := Context(parent)
		assert.Equal(t, "parent", ctx.Value(ctxKey{}))
		assert.Equal(t, "*local.Transport", localTransportType(t, ctx))
	})
}

func TestContextCanDecodeTheOutboundEvalService(t *testing.T) {
	for name, ctx := range map[string]context.Context{
		"Context":     Context(context.Background()),
		"BaseContext": BaseContext(),
	} {
		t.Run(name, func(t *testing.T) {
			var eval option.Service
			err := json.UnmarshalContext(ctx, []byte(`{"type":"`+constant.TypeOutboundEval+`","tag":"eval"}`), &eval)
			require.NoError(t, err)
			assert.Equal(t, constant.TypeOutboundEval, eval.Type)
		})
	}
}
