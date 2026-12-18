package glamour

import (
	"time"

	"github.com/getlantern/glamour"
	"github.com/sagernet/sing-box/adapter"
)

const (
	TestStreamSpec = testStreamSpec
	TestKey        = testKey
)

// SetServerRetry sets how often a failed stream server is retried, and
// returns a func that puts it back.
func SetServerRetry(d time.Duration) func() {
	old := serverRetry
	serverRetry = d
	return func() { serverRetry = old }
}

// InboundMasquerade is where a glamour inbound splices.
func InboundMasquerade(ib adapter.Inbound) glamour.StreamMasquerade {
	_, m := ib.(*Inbound).state()
	return m
}
