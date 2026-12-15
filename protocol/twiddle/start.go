package twiddle

import (
	"fmt"

	tw "github.com/getlantern/twiddle"
	"github.com/getlantern/twiddle/shapingmodel"

	"github.com/getlantern/lantern-box/constant"
)

// startModel is the model twiddle2 shapes each connection's first packets
// after the opening from, which twiddle ships alongside the transport that uses it.
//
// twiddle2 is twiddle with start shaping, under its own type so the bandit can
// compare the two. They are not compatible on the wire: both ends of a
// connection must use the same type. In schedule mode, the default, both ends
// derive a plan of records from the model and check what they receive against
// it, so the plan is part of twiddle2's wire protocol: a twiddle update that
// changes it, through the model, the sampler or the planner, needs a new type
// here too. TestStartPlanIsPinned fails when it changes for a sample of seeds.
// A new mode needs a new type as well, since a client that does not know a
// mode fails to build the outbound, and
// clients advertise only the type.
//
// mode is the start_shaping option. For twiddle, typ, it must be empty.
func startModel(typ, mode string) (tw.StartModel, tw.StartMode, error) {
	if typ != constant.TypeTwiddle2 {
		if mode != "" {
			return nil, 0, fmt.Errorf("twiddle: start_shaping is for %s, not %s", constant.TypeTwiddle2, typ)
		}
		return nil, 0, nil
	}
	var m tw.StartMode
	switch mode {
	case "", "schedule":
		m = tw.StartSchedule
	case "sizes":
		m = tw.StartSizes
	default:
		return nil, 0, fmt.Errorf("twiddle: unknown start_shaping %q", mode)
	}
	model, err := shapingmodel.Default()
	return model, m, err
}
