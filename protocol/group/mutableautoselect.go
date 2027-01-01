package group

import (
	"context"

	A "github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/adapter/outbound"
	"github.com/sagernet/sing-box/log"

	"github.com/getlantern/lantern-box/option"
	"github.com/getlantern/lantern-box/protocol/group/autoselect"
)

// MutableAutoSelect preserves the original group type for existing callers.
type MutableAutoSelect = autoselect.MutableAutoSelect

// RegisterMutableAutoSelect registers the mutable auto-selection outbound.
func RegisterMutableAutoSelect(registry *outbound.Registry) { autoselect.Register(registry) }

// NewMutableAutoSelect constructs a group whose membership can change at runtime.
func NewMutableAutoSelect(ctx context.Context, router A.Router, logger log.ContextLogger, tag string, options option.MutableAutoSelectOutboundOptions) (A.Outbound, error) {
	return autoselect.New(ctx, router, logger, tag, options)
}
