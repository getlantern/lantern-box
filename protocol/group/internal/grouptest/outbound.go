// Package grouptest supplies controllable outbounds and connections for group tests.
package grouptest

import (
	"context"
	"net"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing/common/metadata"
	"github.com/stretchr/testify/mock"
)

// Outbound uses per-call hooks when set and mock expectations otherwise.
type Outbound struct {
	mock.Mock
	adapter.Outbound
	Name     string
	TypeName string
	Networks []string
	// Dial overrides the mock expectation for each dial.
	Dial   func(context.Context) (net.Conn, error)
	DialTo func(context.Context, metadata.Socksaddr) (net.Conn, error)
	Listen func(context.Context) (net.PacketConn, error)
	// OnNetwork runs before each network lookup.
	OnNetwork func()
}

// Tag identifies this outbound by Name.
func (m *Outbound) Tag() string { return m.Name }

// Network returns the configured networks or both TCP and UDP by default.
func (m *Outbound) Network() []string {
	if m.OnNetwork != nil {
		m.OnNetwork()
	}
	if m.Networks != nil {
		return m.Networks
	}
	return []string{"tcp", "udp"}
}

// DialContext gives the destination-aware hook precedence over Dial.
func (m *Outbound) DialContext(ctx context.Context, network string, destination metadata.Socksaddr) (net.Conn, error) {
	if m.DialTo != nil {
		return m.DialTo(ctx, destination)
	}
	if m.Dial != nil {
		return m.Dial(ctx)
	}
	args := m.Called()
	conn, _ := args.Get(0).(net.Conn)
	return conn, args.Error(1)
}

// ListenPacket uses Listen when provided, allowing a fresh handle per call.
func (m *Outbound) ListenPacket(ctx context.Context, destination metadata.Socksaddr) (net.PacketConn, error) {
	if m.Listen != nil {
		return m.Listen(ctx)
	}
	args := m.Called()
	pc, _ := args.Get(0).(net.PacketConn)
	return pc, args.Error(1)
}

// Manager resolves only the outbounds in Members.
type Manager struct {
	mock.Mock
	adapter.OutboundManager
	Members map[string]adapter.Outbound
}

// Outbound reports whether the requested tag is present in Members.
func (m *Manager) Outbound(tag string) (adapter.Outbound, bool) {
	o, ok := m.Members[tag]
	return o, ok
}

// Type returns the configured protocol name, which defaults to empty.
func (m *Outbound) Type() string { return m.TypeName }
