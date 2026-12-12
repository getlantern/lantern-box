package metrics

import (
	"os"
	"testing"
	"time"
)

// Tests read the metrics soon after counting; flush often so they don't wait
// out the production interval.
func TestMain(m *testing.M) {
	flushInterval = 10 * time.Millisecond
	os.Exit(m.Run())
}
