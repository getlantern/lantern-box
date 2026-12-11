package group

import (
	"testing"

	lConst "github.com/getlantern/lantern-box/constant"
)

// twiddle2's default schedule mode adds round trips to every probe, so it
// must get more time than twiddle or slow routes fail it where they pass
// twiddle.
func TestTwiddle2ProbeTimeoutExceedsTwiddle(t *testing.T) {
	two, one := behaviorFor(lConst.TypeTwiddle2).probeTimeout, behaviorFor(lConst.TypeTwiddle).probeTimeout
	if two <= one {
		t.Fatalf("twiddle2 probe timeout %v, want more than twiddle's %v", two, one)
	}
}
