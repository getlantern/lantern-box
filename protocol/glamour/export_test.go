package glamour

import (
	"time"

	"github.com/getlantern/glamour"
)

const (
	// TestStreamSpec is a stream spec for tests, at the shortest epoch.
	TestStreamSpec = testStreamSpec
	// TestKey is TestStreamSpec's key, base64.
	TestKey = testKey
)

// SetServerRetry sets how often a failed stream server is retried, and
// returns a func that puts it back.
func SetServerRetry(d time.Duration) func() {
	old := serverRetry
	serverRetry = d
	return func() { serverRetry = old }
}

// SetNewStreamServer replaces how stream servers are made, and returns a
// func that puts it back.
func SetNewStreamServer(f func(*glamour.Program, glamour.StreamServerConfig) (*glamour.StreamServer, error)) func() {
	old := newStreamServer
	newStreamServer = f
	return func() { newStreamServer = old }
}

// SetDetourChecked sets a func that gets each late detour check's inbound
// tag and result, and returns a func that clears it.
func SetDetourChecked(f func(tag string, err error)) func() {
	testDetourChecked = f
	return func() { testDetourChecked = nil }
}

// SetBeforeDetourCheck sets a func run before each inbound's detour check,
// and returns a func that clears it.
func SetBeforeDetourCheck(f func(tag string)) func() {
	testBeforeDetourCheck = f
	return func() { testBeforeDetourCheck = nil }
}
