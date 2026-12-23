//go:build with_quic

package main

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net"

	"github.com/getlantern/glamour"
	"github.com/sagernet/sing-box/common/tls"
	"github.com/sagernet/sing-box/option"
	qtls "github.com/sagernet/sing-quic"
	"github.com/sagernet/sing-quic/hysteria2"
	"github.com/sagernet/sing/common/json/badoption"
	"github.com/sagernet/sing/common/logger"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"

	box "github.com/getlantern/lantern-box"
	lbOption "github.com/getlantern/lantern-box/option"
	"github.com/getlantern/lantern-box/protocol/hysteria2x"
)

// normalize stands where the hysteria2x inbound's Initial normalizer will
// go (glamour DESIGN §16 phase 3): between the socket, after the arrival
// log, and the hysteria2 service, as glamour-loop's server puts the spec's
// server side.
//
// TODO(G4b2): the normalizer isn't built, so the server is a stock
// hysteria2 inbound and serverObfs refuses engine specs. Once the inbound
// has it, wrap pc here in the spec's server side, as that inbound will,
// and let serverObfs accept engine specs.
var normalize = func(prog *glamour.Program, key []byte, pc net.PacketConn) (net.PacketConn, error) {
	return pc, nil
}

// stockObfs is the obfs a stock hysteria2 inbound runs to serve a spec.
type stockObfs struct {
	salamander         string
	gecko              string
	geckoMin, geckoMax int
}

// serverObfs is how a stock hysteria2 inbound serves prog: as it is for a
// client_only spec, and with the native obfs the spec matches, keyed with
// the spec's key, for a stock_compatible one. An engine spec needs the
// normalizer, which isn't built (normalize).
func serverObfs(prog *glamour.Program, key []byte) (stockObfs, error) {
	switch prog.Class() {
	case glamour.ClientOnly:
		return stockObfs{}, nil
	case glamour.StockCompatible:
		s, ok := prog.Stock()
		if !ok {
			return stockObfs{}, fmt.Errorf("spec is stock_compatible, but glamour names no stock obfs for it")
		}
		if len(key) == 0 {
			return stockObfs{}, fmt.Errorf("spec does %s, which needs a key", s.Type)
		}
		switch s.Type {
		case "salamander":
			return stockObfs{salamander: string(key)}, nil
		case "gecko":
			return stockObfs{gecko: string(key), geckoMin: s.MinPacketSize, geckoMax: s.MaxPacketSize}, nil
		}
		return stockObfs{}, fmt.Errorf("spec does %s, which a stock hysteria2 inbound doesn't run", s.Type)
	}
	return stockObfs{}, fmt.Errorf("spec class %s needs the hysteria2x inbound's Initial normalizer, which isn't built: glamour-eval's server is a stock hysteria2 inbound, so only client_only and stock_compatible specs run", prog.Class())
}

// clientRuns reports why the hysteria2x outbound, glamour-eval's client,
// would refuse prog, by the outbound's own check, so a server never says
// ready for a spec no run could dial.
func clientRuns(prog *glamour.Program, key []byte) error {
	opts := lbOption.Hysteria2XOutboundOptions{Shaping: string(prog.CanonicalJSON())}
	if len(key) > 0 {
		opts.ShapingKey = base64.StdEncoding.EncodeToString(key)
	}
	return hysteria2x.CheckShaping(opts)
}

// Serve runs a stock hysteria2 inbound for prog on pc, with an echo
// service behind it, presenting certPEM. It is the sing-quic service that
// sing-box's hysteria2 inbound runs, with its defaults, started on a socket
// glamour-eval hands it, so the arrival log and the normalizer can stand
// beneath it.
func Serve(prog *glamour.Program, key, certPEM, keyPEM []byte, pc net.PacketConn) (io.Closer, error) {
	obfs, err := serverObfs(prog, key)
	if err != nil {
		return nil, &StageError{StageServe, err}
	}
	if err := clientRuns(prog, key); err != nil {
		return nil, &StageError{StageServe, err}
	}
	npc, err := normalize(prog, key, pc)
	if err != nil {
		return nil, &StageError{StageServe, err}
	}
	ctx := box.BaseContext()
	tlsConfig, err := tls.NewServer(ctx, logger.NOP(), option.InboundTLSOptions{
		Enabled:     true,
		Certificate: badoption.Listable[string]{string(certPEM)},
		Key:         badoption.Listable[string]{string(keyPEM)},
	})
	if err != nil {
		return nil, &StageError{StageListen, err}
	}
	if err := tlsConfig.Start(); err != nil {
		return nil, &StageError{StageListen, err}
	}
	svc, err := hysteria2.NewService[int](hysteria2.ServiceOptions{
		Context:            ctx,
		Logger:             logger.NOP(),
		SalamanderPassword: obfs.salamander,
		GeckoPassword:      obfs.gecko,
		GeckoMinPacketSize: obfs.geckoMin,
		GeckoMaxPacketSize: obfs.geckoMax,
		TLSConfig:          tlsConfig,
		QUICOptions:        serverQUIC,
		Handler:            echoHandler{},
	})
	if err != nil {
		tlsConfig.Close()
		return nil, &StageError{StageListen, err}
	}
	svc.UpdateUsers([]int{0}, []string{password})
	if err := svc.Start(npc); err != nil {
		tlsConfig.Close()
		return nil, &StageError{StageListen, err}
	}
	return closers{svc, tlsConfig}, nil
}

type closers []io.Closer

func (c closers) Close() error {
	for _, x := range c {
		x.Close()
	}
	return nil
}

// StageError is an error at a stage: Serve's errors say whether the spec's
// server side failed (StageServe) or the host did (StageListen).
type StageError struct {
	Stage string
	Err   error
}

func (e *StageError) Error() string { return e.Err.Error() }

// serverQUIC is the inbound's QUIC options, its defaults; tests replace it.
var serverQUIC qtls.QUICOptions

// echoHandler echoes every stream, whatever destination it asks for, and
// refuses UDP sessions.
type echoHandler struct{}

// echoStream echoes one stream; tests replace it.
var echoStream = func(conn net.Conn) error {
	_, err := io.Copy(conn, conn)
	return err
}

func (echoHandler) NewConnectionEx(ctx context.Context, conn net.Conn, source M.Socksaddr, destination M.Socksaddr, onClose N.CloseHandlerFunc) {
	go func() {
		err := echoStream(conn)
		conn.Close()
		if onClose != nil {
			onClose(err)
		}
	}()
}

func (echoHandler) NewPacketConnectionEx(ctx context.Context, conn N.PacketConn, source M.Socksaddr, destination M.Socksaddr, onClose N.CloseHandlerFunc) {
	conn.Close()
	if onClose != nil {
		onClose(nil)
	}
}
