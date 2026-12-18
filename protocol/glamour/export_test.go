package glamour

import "time"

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
