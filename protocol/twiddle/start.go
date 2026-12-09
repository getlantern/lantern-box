package twiddle

import (
	tw "github.com/getlantern/twiddle"
	"github.com/getlantern/twiddle/shapingmodel"
)

// startModel is the model twiddle2 shapes each connection's first packets
// from, which twiddle ships alongside the transport that uses it.
//
// twiddle2 is twiddle with start shaping, under its own type so the bandit can
// compare the two. They are not compatible on the wire: both ends of a
// connection must use the same type. The model's draws are part of twiddle2's
// wire protocol, so a twiddle update that changes them needs a new type here
// too.
func startModel() (tw.StartModel, error) {
	return shapingmodel.Default()
}
