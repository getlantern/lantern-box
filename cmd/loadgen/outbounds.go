package main

import (
	"context"
	"errors"
	"fmt"

	sbox "github.com/sagernet/sing-box"
	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing/common/json"
	"github.com/sagernet/sing/service"

	box "github.com/getlantern/lantern-box"
	"github.com/getlantern/lantern-box/protocol/glamour"
	"github.com/getlantern/lantern-box/protocol/hysteria2x"
	"github.com/getlantern/lantern-box/tracker/clientcontext"
)

// deviceRegistry creates each device's outbound through that device's own
// clientcontext.Injector, so every device sends its own ClientInfo. Outbounds
// with no entry in byTag send no client-info frame.
type deviceRegistry struct {
	adapter.OutboundRegistry
	byTag map[string]adapter.OutboundRegistry
}

func (r *deviceRegistry) CreateOutbound(ctx context.Context, router adapter.Router, logger log.ContextLogger, tag string, outboundType string, options any) (adapter.Outbound, error) {
	if registry, ok := r.byTag[tag]; ok {
		return registry.CreateOutbound(ctx, router, logger, tag, outboundType, options)
	}
	return r.OutboundRegistry.CreateOutbound(ctx, router, logger, tag, outboundType, options)
}

func (r *deviceRegistry) Upstream() any { return r.OutboundRegistry }

// identify makes the outbound tagged info.DeviceID send info at the start of
// every flow.
func (r *deviceRegistry) identify(info clientcontext.ClientInfo) error {
	// Install wraps the registry of the context it is given, so each device
	// gets a context of its own holding the shared registry.
	ctx := service.ContextWithRegistry(context.Background(), service.NewRegistry())
	service.MustRegister[adapter.OutboundRegistry](ctx, r.OutboundRegistry)
	injector := clientcontext.NewInjector(func() clientcontext.ClientInfo { return info }, info.DeviceID)
	if err := injector.Install(ctx); err != nil {
		return err
	}
	r.byTag[info.DeviceID] = service.FromContext[adapter.OutboundRegistry](ctx)
	return nil
}

type deviceSpec struct {
	info       clientcontext.ClientInfo
	identified bool
}

// startOutbounds starts a box holding one outbound per device, built from
// outboundJSON and tagged with the device's ID. It returns the outbounds in
// the order of devices.
func startOutbounds(outboundJSON []byte, devices []deviceSpec, logLevel string) (*sbox.Box, []adapter.Outbound, error) {
	ctx := box.BaseContext()
	registry := &deviceRegistry{
		OutboundRegistry: service.FromContext[adapter.OutboundRegistry](ctx),
		byTag:            make(map[string]adapter.OutboundRegistry),
	}
	options := option.Options{Log: &option.LogOptions{Level: logLevel, Timestamp: true}}
	if logLevel == "off" {
		options.Log = &option.LogOptions{Disabled: true}
	}
	for _, device := range devices {
		// Parsed once per device: an outbound may keep or change its options.
		outbound, err := json.UnmarshalExtendedContext[option.Outbound](ctx, outboundJSON)
		if err != nil {
			return nil, nil, fmt.Errorf("parsing outbound: %w", err)
		}
		if outbound.Type == "" {
			return nil, nil, errors.New("parsing outbound: no type")
		}
		outbound.Tag = device.info.DeviceID
		options.Outbounds = append(options.Outbounds, outbound)
		if device.identified {
			if err := registry.identify(device.info); err != nil {
				return nil, nil, err
			}
		}
	}
	service.MustRegister[adapter.OutboundRegistry](ctx, registry)

	// A box starts with a glamour or hysteria2x outbound whose shaping spec
	// cannot run, with that outbound refusing every dial. The devices'
	// outbounds are alike, so one is checked.
	one := option.Options{Outbounds: options.Outbounds[:min(1, len(options.Outbounds))]}
	if err := errors.Join(glamour.CheckOptions(one), hysteria2x.CheckOptions(one)); err != nil {
		return nil, nil, fmt.Errorf("the outbound cannot run: %w", err)
	}
	instance, err := sbox.New(sbox.Options{Context: ctx, Options: options})
	if err != nil {
		return nil, nil, fmt.Errorf("building outbounds: %w", err)
	}
	if err := instance.Start(); err != nil {
		instance.Close()
		return nil, nil, fmt.Errorf("starting outbounds: %w", err)
	}
	outbounds := make([]adapter.Outbound, len(devices))
	for i, device := range devices {
		out, ok := instance.Outbound().Outbound(device.info.DeviceID)
		if !ok {
			instance.Close()
			return nil, nil, fmt.Errorf("outbound %s was not created", device.info.DeviceID)
		}
		outbounds[i] = out
	}
	return instance, outbounds, nil
}
