package group

import (
	"testing"
	"time"

	lConst "github.com/getlantern/lantern-box/constant"
)

// twiddle2's default schedule mode adds round trips to a probe that opens a
// new tunnel, so it gets 5s where twiddle gets the default, or slow routes
// fail it where they pass twiddle.
func TestTwiddle2ProbeTimeout(t *testing.T) {
	if got := behaviorFor(lConst.TypeTwiddle2).probeTimeout; got != 5*time.Second {
		t.Fatalf("twiddle2 probe timeout %v, want 5s", got)
	}
	if got := behaviorFor(lConst.TypeTwiddle).probeTimeout; got != defaultProbeTimeout {
		t.Fatalf("twiddle probe timeout %v, want the default %v", got, defaultProbeTimeout)
	}
}
