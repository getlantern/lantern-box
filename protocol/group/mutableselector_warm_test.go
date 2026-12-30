package group

import (
	"testing"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/experimental/clashmode"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing/service"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/getlantern/lantern-box/option"
)

type selectorTestDNSRouter struct{ adapter.DNSRouter }

func (selectorTestDNSRouter) ClearCache() {}

type warmableOutbound struct {
	*mockOutbound
	warmups int
}

func (o *warmableOutbound) WarmUp() { o.warmups++ }

func TestMutableSelectorWarmsOnlyActiveSelection(t *testing.T) {
	for _, mode := range []string{"auto", "manual"} {
		t.Run(mode, func(t *testing.T) {
			first := &warmableOutbound{mockOutbound: &mockOutbound{tag: "first"}}
			second := &warmableOutbound{mockOutbound: &mockOutbound{tag: "second"}}
			mgr := newSyncOutboundManager(first, second)
			ctx := service.ContextWith[adapter.OutboundManager](t.Context(), mgr)
			ctx = service.ContextWith[adapter.DNSRouter](ctx, selectorTestDNSRouter{})
			logger := log.NewNOPFactory().Logger()
			out, err := NewMutableSelector(ctx, nil, logger, "manual", option.MutableSelectorOutboundOptions{Outbounds: []string{"first", "second"}})
			require.NoError(t, err)
			s := out.(*MutableSelector)
			modes := clashmode.NewManager(ctx, logger, mode, []string{"auto", "manual"})
			service.MustRegisterPtr(ctx, modes)

			for _, stage := range adapter.ListStartStages {
				require.NoError(t, adapter.LegacyStart(s, stage))
				if stage != adapter.StartStateStarted {
					assert.Zero(t, first.warmups, "members must finish post-start first")
				}
			}
			require.Equal(t, "first", s.Now())
			replacement := &warmableOutbound{mockOutbound: &mockOutbound{tag: "first"}}
			mgr.set(replacement)
			_, err = s.Replace("first")
			require.NoError(t, err)
			assert.Equal(t, first.warmups, replacement.warmups)
			assert.Zero(t, second.warmups)
			if mode == "auto" {
				assert.Zero(t, first.warmups)
				require.True(t, s.SelectOutbound("second"))
				assert.Zero(t, second.warmups)
				modes.SetMode("manual")
				require.True(t, s.SelectOutbound("first"))
				assert.Equal(t, 1, replacement.warmups)
				assert.Zero(t, second.warmups, "switching modes must not warm the previous selection")
				modes.SetMode("auto")
				modes.SetMode("manual")
				assert.Equal(t, 1, replacement.warmups, "wait for the explicit selection")
				require.True(t, s.SelectOutbound(s.Now()))
				assert.Equal(t, 2, replacement.warmups, "returning to the same tag must warm it again")
				return
			}
			assert.Equal(t, 1, first.warmups)
			require.False(t, s.SelectOutbound("missing"))
			assert.Equal(t, 1, first.warmups)
			require.True(t, s.SelectOutbound("second"))
			assert.Equal(t, 1, second.warmups)
			require.True(t, s.SelectOutbound("second"))
			assert.Equal(t, 2, second.warmups, "a reselected member may have cooled")
		})
	}
}
