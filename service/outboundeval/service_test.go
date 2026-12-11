package outboundeval

import (
	"context"
	"crypto/x509"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	A "github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing/common/ntp"
	"github.com/sagernet/sing/service"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/getlantern/lantern-box/option"
)

func contextWithOutbounds(outbounds map[string]A.Outbound) context.Context {
	return service.ContextWith[A.OutboundManager](
		context.Background(), &assignmentTestManager{outbounds: outbounds},
	)
}

// wiredService is a service pointed at a stub control API, wired as Start would
// wire it but without the cycle loop running.
func wiredService(t *testing.T, handler http.HandlerFunc) *Service {
	t.Helper()
	server := httptest.NewTLSServer(handler)
	t.Cleanup(server.Close)

	options := testOptions()
	options.AcquireURL = server.URL + "/assignments"
	options.AttestURL = server.URL + "/attestations"
	options.SubmitURL = server.URL + "/reports"

	control := &stubOutbound{tag: "direct", address: server.Listener.Addr().String()}
	s := newTestService(t, options)
	s.outbounds = &assignmentTestManager{outbounds: map[string]A.Outbound{"direct": control}}
	s.api = newAPIClient(s.ctx, control, time.Now, s.options)
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	s.api.http.Transport.(*http.Transport).TLSClientConfig.RootCAs = roots
	s.attest = s.api.attest
	return s
}

func TestNewServiceAppliesDefaults(t *testing.T) {
	options := testOptions()
	options.MinFreshSessionDelay = 0
	s := newTestService(t, options)

	assert.Equal(t, defaultControlOutboundTag, s.options.ControlOutboundTag)
	assert.Equal(t, 5*time.Minute, time.Duration(s.options.PollInterval))
	assert.Equal(t, 5*time.Minute, time.Duration(s.options.NoAssignmentInterval))
	assert.Equal(t, defaultMaxRetryBackoff, time.Duration(s.options.MaxRetryBackoff))
	assert.Equal(t, defaultRequestTimeout, time.Duration(s.options.RequestTimeout))
	assert.Equal(t, defaultMinFreshSessionDelay, time.Duration(s.options.MinFreshSessionDelay))
	assert.EqualValues(t, defaultMaxResponseBytes, s.options.MaxResponseBytes)
	assert.EqualValues(t, defaultMaxAssignmentBytes, s.options.MaxAssignmentBytes)
	assert.EqualValues(t, defaultMaxWindows, s.options.MaxWindows)
	assert.EqualValues(t, defaultMaxAttemptsPerWindow, s.options.MaxAttemptsPerWindow)
}

func TestDefaultPollingLeavesRoomWithinRunnerActivityWindow(t *testing.T) {
	s := newTestService(t, testOptions())
	const assignmentLifetime = 15 * time.Minute
	const activityWindow = 30 * time.Minute

	// While the runner runs, no gap between its requests outlasts both an
	// assignment's lifetime and a poll interval.
	for _, interval := range []time.Duration{
		time.Duration(s.options.PollInterval),
		time.Duration(s.options.NoAssignmentInterval),
	} {
		assert.Less(t, max(assignmentLifetime, interval), activityWindow)
	}
}

func TestNewServiceRejectsUnusableOptions(t *testing.T) {
	for name, mutate := range map[string]func(*option.OutboundEvalServiceOptions){
		"no acquire url":  func(o *option.OutboundEvalServiceOptions) { o.AcquireURL = "" },
		"no attest url":   func(o *option.OutboundEvalServiceOptions) { o.AttestURL = "" },
		"no submit url":   func(o *option.OutboundEvalServiceOptions) { o.SubmitURL = "" },
		"no token":        func(o *option.OutboundEvalServiceOptions) { o.Token = "" },
		"no country":      func(o *option.OutboundEvalServiceOptions) { o.CountryCode = "" },
		"long country":    func(o *option.OutboundEvalServiceOptions) { o.CountryCode = "RUS" },
		"numeric country": func(o *option.OutboundEvalServiceOptions) { o.CountryCode = "12" },
		"relative state":  func(o *option.OutboundEvalServiceOptions) { o.StatePath = "state" },
	} {
		t.Run(name, func(t *testing.T) {
			options := testOptions()
			mutate(&options)
			_, err := NewService(context.Background(), log.NewNOPFactory().Logger(), "eval", options)
			assert.Error(t, err)
		})
	}
}

func TestNewServiceValidatesControlURLs(t *testing.T) {
	for _, endpoint := range []struct {
		name string
		set  func(*option.OutboundEvalServiceOptions, string)
	}{
		{"acquire_url", func(o *option.OutboundEvalServiceOptions, value string) { o.AcquireURL = value }},
		{"attest_url", func(o *option.OutboundEvalServiceOptions, value string) { o.AttestURL = value }},
		{"submit_url", func(o *option.OutboundEvalServiceOptions, value string) { o.SubmitURL = value }},
	} {
		for _, test := range []struct {
			name  string
			url   string
			valid bool
		}{
			{"https", "https://control.example/api", true},
			{"https with port", "https://control.example:8443/api", true},
			{"https with IPv6", "https://[::1]:8443/api", true},
			{"http", "http://control.example/api", false},
			{"other scheme", "ftp://control.example/api", false},
			{"relative", "/api", false},
			{"scheme relative", "//control.example/api", false},
			{"missing hostname", "https:///api", false},
			{"port without hostname", "https://:443/api", false},
			{"opaque", "https:control.example/api", false},
			{"malformed", "https://control.example/%zz", false},
			{"port out of range", "https://control.example:65537/api", false},
		} {
			for _, token := range []string{"", "token"} {
				tokenState := "without token"
				if token != "" {
					tokenState = "with token"
				}
				t.Run(endpoint.name+"/"+test.name+"/"+tokenState, func(t *testing.T) {
					options := testOptions()
					options.Token = token
					endpoint.set(&options, test.url)
					created, err := NewService(context.Background(), log.NewNOPFactory().Logger(), "eval", options)
					if !test.valid {
						require.EqualError(t, err, endpoint.name+" must be an absolute HTTPS URL with a hostname")
						assert.Nil(t, created)
					} else if token == "" {
						require.EqualError(t, err, "token is required")
						assert.Nil(t, created)
					} else {
						require.NoError(t, err)
						require.NoError(t, created.Close())
					}
				})
			}
		}
	}
}

// A box that keeps its own clock is the one this service reads, rather than
// starting a second time service beside it.
func TestStartUsesTheBoxsTimeService(t *testing.T) {
	pinned := time.Now().UTC().Add(4 * time.Hour)
	ctx := service.ContextWith[ntp.TimeService](contextWithOutbounds(map[string]A.Outbound{
		"direct": &stubOutbound{tag: "direct"},
	}), fixedTime{at: pinned})
	created, err := NewService(ctx, log.NewNOPFactory().Logger(), "eval", testOptions())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, created.Close()) })

	require.NoError(t, created.Start(A.StartStateStarted))

	assert.Equal(t, pinned, created.(*Service).timeService.TimeFunc()())
}

// An NTP server that never answers costs the box's start nothing: the first
// sync runs on the runner, not in Start.
func TestStartDoesNotWaitForTheClock(t *testing.T) {
	silent, err := net.ListenPacket("udp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { silent.Close() })
	options := testOptions()
	options.NTPServer = silent.LocalAddr().String()
	created, err := NewService(contextWithOutbounds(map[string]A.Outbound{
		"direct": &stubOutbound{tag: "direct"},
	}), log.NewNOPFactory().Logger(), "eval", options)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, created.Close()) })

	start := time.Now()
	require.NoError(t, created.Start(A.StartStateStarted))

	assert.Less(t, time.Since(start), time.Second)
}

// The first sync's NTP read ignores cancellation, so Close must not wait for a
// silent server.
func TestCloseDoesNotWaitForTheClock(t *testing.T) {
	silent, err := net.ListenPacket("udp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { silent.Close() })
	options := testOptions()
	options.NTPServer = silent.LocalAddr().String()
	created, err := NewService(contextWithOutbounds(map[string]A.Outbound{
		"direct": &stubOutbound{tag: "direct"},
	}), log.NewNOPFactory().Logger(), "eval", options)
	require.NoError(t, err)
	require.NoError(t, created.Start(A.StartStateStarted))
	buf := make([]byte, 64)
	require.NoError(t, silent.SetReadDeadline(time.Now().Add(time.Second)))
	_, _, err = silent.ReadFrom(buf)
	require.NoError(t, err, "the first sync reached the server")

	start := time.Now()
	require.NoError(t, created.Close())

	assert.Less(t, time.Since(start), time.Second)
}

func TestStartRequiresTheControlOutbound(t *testing.T) {
	for name, outbounds := range map[string]map[string]A.Outbound{
		"another outbound":    {"proxy": &stubOutbound{tag: "proxy"}},
		"no outbounds at all": {},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := contextWithOutbounds(outbounds)
			created, err := NewService(ctx, log.NewNOPFactory().Logger(), "eval", testOptions())
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, created.Close()) })
			assert.Error(t, created.Start(A.StartStateStarted))
		})
	}
}

func TestStartMeasuresNothingBeforeItsStage(t *testing.T) {
	requests := 0
	s := wiredService(t, func(http.ResponseWriter, *http.Request) { requests++ })

	for _, stage := range []A.StartStage{A.StartStateInitialize, A.StartStateStart, A.StartStatePostStart} {
		require.NoError(t, s.Start(stage))
	}
	assert.False(t, s.started.Load())
	assert.Zero(t, requests)
}

func TestCloseIsIdempotentAndPromptWithoutAStart(t *testing.T) {
	s := newTestService(t, testOptions())

	done := make(chan struct{})
	go func() {
		defer close(done)
		require.NoError(t, s.Close())
		require.NoError(t, s.Close())
	}()
	select {
	case <-done:
	case <-time.After(closeGracePeriod):
		t.Fatal("Close blocked on a cycle that never ran")
	}
}
