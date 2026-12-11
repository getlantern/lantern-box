package twiddle

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"testing"

	tw "github.com/getlantern/twiddle"

	"github.com/getlantern/lantern-box/constant"
)

// startPlanDigest pins the plans twiddle2's schedule mode exchanges with the
// model it ships, which both ends of a connection must agree on.
const startPlanDigest = "4afe97b0d395c65296a09a494946bf3b13f44bd4c5e312a68f0255fabd961ae7"

// TestStartPlanIsPinned fails when a twiddle update changes the records a
// schedule-mode twiddle2 connection exchanges, whether through the model, the
// sampler or the planner. Ends on either side of such an update disagree on
// the connections whose seeds plan differently, which looks intermittent since
// each connection has its own seed. Such an update needs a new type (see
// startModel), not a new digest. It samples 1,024 seeds, so a change confined
// to plans none of them reach can slip past it.
func TestStartPlanIsPinned(t *testing.T) {
	// The model and mode twiddle2's constructors get by default.
	m, mode, err := startModel(constant.TypeTwiddle2, "")
	if err != nil {
		t.Fatal(err)
	}
	if mode != tw.StartSchedule {
		t.Fatalf("twiddle2's default mode is %v, want StartSchedule", mode)
	}
	h := sha256.New()
	for i := range 1024 {
		var seed [32]byte
		binary.LittleEndian.PutUint32(seed[:], uint32(i))
		plan, err := tw.StartPlan(m, seed)
		if err != nil {
			t.Fatal(err)
		}
		binary.Write(h, binary.LittleEndian, int32(len(plan)))
		for _, r := range plan {
			binary.Write(h, binary.LittleEndian, int32(r))
		}
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != startPlanDigest {
		t.Fatalf("twiddle2's start plans changed: digest %s, want %s", got, startPlanDigest)
	}
}
