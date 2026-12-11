// Package outboundeval measures paired outbounds and reports the results to a control API.
package outboundeval

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	A "github.com/sagernet/sing-box/adapter"
	boxService "github.com/sagernet/sing-box/adapter/service"
	"github.com/sagernet/sing-box/common/dialer"
	"github.com/sagernet/sing-box/log"
	O "github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing/common/json/badoption"
	M "github.com/sagernet/sing/common/metadata"
	"github.com/sagernet/sing/common/ntp"
	"github.com/sagernet/sing/service"

	"github.com/getlantern/lantern-box/constant"
	"github.com/getlantern/lantern-box/option"
)

// Defaults for every option left unset.
const (
	defaultControlOutboundTag   = "direct"
	defaultPollInterval         = 5 * time.Minute
	defaultNoAssignmentInterval = 5 * time.Minute
	defaultMaxRetryBackoff      = 10 * time.Minute
	// defaultRequestTimeout divides the server's default sample, three attempts
	// in a 45s window, so that after a quick attestation every attempt starts
	// even when each one times out.
	defaultRequestTimeout       = 15 * time.Second
	defaultMaxResponseBytes     = 1 << 20
	defaultMaxAssignmentBytes   = 32 << 20
	defaultMaxWindows           = 8
	defaultMaxAttemptsPerWindow = 8
	defaultNTPServer            = "pool.ntp.org:123"
	defaultMinFreshSessionDelay = 30 * time.Second
)

// closeGracePeriod is how long Close waits for the cycle to unwind. It stays
// under sing-box's stop timeout so a measurement in flight cannot fail box
// shutdown.
const closeGracePeriod = 3 * time.Second

// RegisterService adds the outbound evaluation service to a sing-box service
// registry.
func RegisterService(registry *boxService.Registry) {
	boxService.Register[option.OutboundEvalServiceOptions](registry, constant.TypeOutboundEval, NewService)
}

// Service is the measurement runner. It runs at most one assignment and then
// stops: once its report is accepted, once the server refuses its token or the
// assignment, once the assignment fails the service's own validation, or once
// the assignment expires.
type Service struct {
	boxService.Adapter

	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}
	logger log.ContextLogger

	options option.OutboundEvalServiceOptions

	// requestKey, lastAsk, expiresAt, report and spentBytes are owned by the
	// run loop.

	// requestKey is the idempotency key of every acquisition, so a retried
	// cycle is handed the same assignment.
	requestKey string
	lastAsk    time.Time
	// expiresAt is zero until an assignment has been acquired.
	expiresAt time.Time
	// report is a measured assignment's report not yet accepted; a retried
	// cycle resubmits it rather than spending the user's data measuring again.
	report *Report
	// spentBytes counts the response bytes measuring has read, over every time
	// the assignment was measured, plus the worst case of a pair in flight or
	// cut short by a restart.
	spentBytes int64

	started   atomic.Bool
	closeOnce sync.Once
	closeErr  error

	// assignmentMu serializes assignment target creation and removal with Close.
	assignmentMu      sync.Mutex
	assignmentTargets []createdTarget

	router    A.Router
	outbounds A.OutboundManager
	endpoints A.EndpointManager
	api       *apiClient
	// timeService keeps the clock a report is judged and stamped against. Start
	// resolves it before anything reads it.
	timeService ntp.TimeService
	// clock is the time service this service owns, nil when the box provides
	// one. Its first sync blocks, so the runner starts it rather than Start.
	clock interface {
		Start() error
		Close() error
	}

	// retryDelay is the gap between the bounded retries inside one cycle, and
	// retryBase the base wait for a retried cycle; both are shortened in tests.
	retryDelay time.Duration
	retryBase  time.Duration

	// measure and attest are the network-facing steps, replaced in tests that
	// exercise grid assembly without a network. measure is called concurrently
	// for the two sides of a pair.
	measure func(ctx context.Context, out A.Outbound, target string) Attempt
	attest  func(ctx context.Context, request AttestationRequest) (Attestation, error)
}

var _ A.Service = (*Service)(nil)

// NewService builds the runner from its options, resolving no outbound and
// making no request until Start reaches A.StartStateStarted.
func NewService(
	ctx context.Context,
	logger log.ContextLogger,
	tag string,
	options option.OutboundEvalServiceOptions,
) (A.Service, error) {
	options = withDefaults(options)
	options.CountryCode = strings.ToUpper(options.CountryCode)
	if err := validateOptions(options); err != nil {
		return nil, err
	}
	runCtx, cancel := context.WithCancel(ctx)
	outbounds := service.FromContext[A.OutboundManager](ctx)
	endpoints := service.FromContext[A.EndpointManager](ctx)
	router := service.FromContext[A.Router](ctx)
	s := &Service{
		Adapter:    boxService.NewAdapter(constant.TypeOutboundEval, tag),
		ctx:        runCtx,
		cancel:     cancel,
		done:       make(chan struct{}),
		logger:     logger,
		options:    options,
		requestKey: rand.Text(),

		router:    router,
		outbounds: outbounds,
		endpoints: endpoints,

		retryDelay: defaultRetryDelay,
		retryBase:  retryBaseWait,
	}
	s.measure = s.measureOnce
	return s, nil
}

func (s *Service) limits() bounds {
	return bounds{
		windows:           s.options.MaxWindows,
		attemptsPerWindow: s.options.MaxAttemptsPerWindow,
		responseBytes:     s.options.MaxResponseBytes,
		assignmentBytes:   s.options.MaxAssignmentBytes,
	}
}

// Start acts only at A.StartStateStarted: creating an assignment's targets any
// earlier races the box's own start.
func (s *Service) Start(stage A.StartStage) error {
	if stage != A.StartStateStarted {
		return nil
	}
	control, found := s.outbounds.Outbound(s.options.ControlOutboundTag)
	if !found {
		return fmt.Errorf("control outbound %q is not declared in this config",
			s.options.ControlOutboundTag)
	}
	if timeService := service.FromContext[ntp.TimeService](s.ctx); timeService != nil {
		s.timeService = timeService
	} else {
		// Cloning the registry keeps this clock off the box's own, where
		// autoselect and urltest would judge TLS validity against it.
		s.ctx = service.ExtendContext(s.ctx)
		server := M.ParseSocksaddr(s.options.NTPServer)
		ntpDialer, err := dialer.New(s.ctx, O.DialerOptions{}, server.IsDomain())
		if err != nil {
			return fmt.Errorf("build ntp dialer: %w", err)
		}
		ntpService := ntp.NewService(ntp.Options{
			Context: s.ctx,
			Dialer:  ntpDialer,
			Logger:  s.logger,
			Server:  server,
		})
		s.clock = ntpService
		// probe.Measure resolves its TLS clock from the context rather than
		// from this service, so the eval targets need it registered too.
		service.MustRegister[ntp.TimeService](s.ctx, ntpService)
		s.timeService = ntpService
	}
	s.api = newAPIClient(s.ctx, control, s.timeService.TimeFunc(), s.options)
	s.attest = s.api.attest
	s.started.Store(true)
	go s.run()
	return nil
}

func (s *Service) Close() error {
	s.closeOnce.Do(func() {
		s.cancel()
		// Removal waits for a target still being created, so it shares the
		// grace period too.
		grace, cancel := context.WithTimeout(context.Background(), closeGracePeriod)
		defer cancel()
		removed := make(chan error, 1)
		go func() { removed <- s.closeAssignmentOutbounds() }()
		select {
		case s.closeErr = <-removed:
		case <-grace.Done():
		}
		if s.started.Load() {
			select {
			case <-s.done:
			case <-grace.Done():
			}
		}
		if grace.Err() != nil {
			s.logger.Warn("outbound evaluation did not stop within ", closeGracePeriod)
		}
		if s.api != nil {
			s.api.close()
		}
	})
	return s.closeErr
}

func withDefaults(options option.OutboundEvalServiceOptions) option.OutboundEvalServiceOptions {
	if options.ControlOutboundTag == "" {
		options.ControlOutboundTag = defaultControlOutboundTag
	}
	if options.PollInterval <= 0 {
		options.PollInterval = badoption.Duration(defaultPollInterval)
	}
	if options.NoAssignmentInterval <= 0 {
		options.NoAssignmentInterval = badoption.Duration(defaultNoAssignmentInterval)
	}
	if options.MaxRetryBackoff <= 0 {
		options.MaxRetryBackoff = badoption.Duration(defaultMaxRetryBackoff)
	}
	if options.RequestTimeout <= 0 {
		options.RequestTimeout = badoption.Duration(defaultRequestTimeout)
	}
	if options.MaxResponseBytes <= 0 {
		options.MaxResponseBytes = defaultMaxResponseBytes
	}
	if options.MaxAssignmentBytes <= 0 {
		options.MaxAssignmentBytes = defaultMaxAssignmentBytes
	}
	if options.MaxWindows == 0 {
		options.MaxWindows = defaultMaxWindows
	}
	if options.MaxAttemptsPerWindow == 0 {
		options.MaxAttemptsPerWindow = defaultMaxAttemptsPerWindow
	}
	if options.MinFreshSessionDelay <= 0 {
		options.MinFreshSessionDelay = badoption.Duration(defaultMinFreshSessionDelay)
	}
	if options.NTPServer == "" {
		options.NTPServer = defaultNTPServer
	}
	return options
}

func validateOptions(options option.OutboundEvalServiceOptions) error {
	for _, endpoint := range []struct {
		name  string
		value string
	}{
		{"acquire_url", options.AcquireURL},
		{"attest_url", options.AttestURL},
		{"submit_url", options.SubmitURL},
	} {
		if endpoint.value == "" {
			return fmt.Errorf("%s is required", endpoint.name)
		}
		if !isHTTPSURL(endpoint.value) {
			return fmt.Errorf("%s must be an absolute HTTPS URL with a hostname", endpoint.name)
		}
	}
	if options.Token == "" {
		return errors.New("token is required")
	}
	if !isCountryCode(options.CountryCode) {
		return fmt.Errorf("country_code %q is not an ISO-3166 alpha-2 code", options.CountryCode)
	}
	if options.StatePath != "" && !filepath.IsAbs(options.StatePath) {
		return errors.New("state_path must be an absolute path")
	}
	return nil
}

func isCountryCode(code string) bool {
	return len(code) == 2 && 'A' <= code[0] && code[0] <= 'Z' && 'A' <= code[1] && code[1] <= 'Z'
}
