package twiddle

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"math/rand/v2"
	"testing"

	"github.com/getlantern/twiddle/shapingmodel"
)

// startScheduleDigest pins the schedules the shipped model draws, which both
// ends of a twiddle2 connection must agree on.
const startScheduleDigest = "da65c32a5cf7583633fe6056a2835d593c20fdc0a159d1fa164d88fcf153aac4"

// TestStartScheduleIsPinned fails when a twiddle update changes the
// schedules the model draws for twiddle2: clients already deployed would draw
// the old ones, and connections between the two whose seeds draw differently
// would fail, which looks intermittent since each connection has its own seed. Such an
// update needs a new type (see startModel), not a new digest. It samples the
// model, one schedule for each of 64 seeds, so a change only to transitions
// those schedules never take can slip past it; and twiddle does not export
// the planner that turns draws into records, so a change there is outside
// what this can catch.
func TestStartScheduleIsPinned(t *testing.T) {
	m, err := shapingmodel.Default()
	if err != nil {
		t.Fatal(err)
	}
	h := sha256.New()
	for i := range 64 {
		var seed [32]byte
		seed[0] = byte(i)
		for _, size := range m.Schedule(rand.New(rand.NewChaCha8(seed)), 43, true) {
			binary.Write(h, binary.LittleEndian, int32(size))
		}
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != startScheduleDigest {
		t.Fatalf("twiddle2's schedules changed: digest %s, want %s", got, startScheduleDigest)
	}
}
