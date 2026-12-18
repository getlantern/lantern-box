// Package outboundeval measures paired outbounds and reports the results to a control API.
package outboundeval

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	A "github.com/sagernet/sing-box/adapter"
	boxService "github.com/sagernet/sing-box/adapter/service"
	"github.com/sagernet/sing-box/common/dialer"
	"github.com/sagernet/sing-box/log"
	O "github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing/common/json/badoption"
	M "github.com/sagernet/sing/common/metadata"
	"github.com/sagernet/sing/common/ntp"
	"github.com/sagernet/sing/common/x/list"
	"github.com/sagernet/sing/service"
	"github.com/sagernet/sing/service/pause"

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

// Grant authorizes one evaluation until ExpiresAt and bounds its measurement traffic.
// Both byte limits must be positive.
type Grant struct {
	Token              string
	CountryCode        string
	ExpiresAt          time.Time
	MaxResponseBytes   int64
	MaxAssignmentBytes int64
}

// Service evaluates at most one grant at a time.
type Service struct {
	boxService.Adapter
	ctx         context.Context
	cancel      context.CancelFunc
	logger      log.ContextLogger
	options     option.OutboundEvalServiceOptions
	control     A.Outbound
	timeService ntp.TimeService
	ntpOptions  ntp.Options
	memory      state
	makeRunner  func(context.Context, Grant) *runner

	mu        sync.Mutex
	desired   Grant
	cancelRun context.CancelFunc
	wake      chan struct{}
	done      chan error
	closeOnce sync.Once
	closeErr  error
}

// clockPause retains the private NTP callback because sing leaves it registered on Close.
type clockPause struct {
	pause.Manager
	callback *list.Element[pause.Callback]
}

func (p *clockPause) RegisterCallback(fn pause.Callback) *list.Element[pause.Callback] {
	p.callback = p.Manager.RegisterCallback(fn)
	return p.callback
}

type runner struct {
	clockPause  *clockPause
	clockDone   chan struct{}
	stateFailed bool
	memory      *state
	ctx         context.Context
	done        chan struct{}
	logger      log.ContextLogger

	options option.OutboundEvalServiceOptions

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

	// assignmentMu serializes target creation with cleanup during cancellation.
	assignmentMu      sync.Mutex
	assignmentTargets []createdTarget

	router      A.Router
	outbounds   A.OutboundManager
	endpoints   A.EndpointManager
	api         *apiClient
	timeService ntp.TimeService
	// clock is nil when the box owns the time service.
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

// NewService returns a service that waits for the box to finish starting.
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
	ctx, cancel := context.WithCancel(ctx)
	s := &Service{
		Adapter: boxService.NewAdapter(constant.TypeOutboundEval, tag),
		ctx:     ctx,
		cancel:  cancel,
		logger:  logger,
		options: options,
		wake:    make(chan struct{}, 1),
	}
	s.makeRunner = s.newRunner
	if !options.StartIdle {
		s.desired = Grant{
			Token:              options.Token,
			CountryCode:        options.CountryCode,
			MaxResponseBytes:   options.MaxResponseBytes,
			MaxAssignmentBytes: options.MaxAssignmentBytes,
		}
		s.wake <- struct{}{}
	}
	s.options.Token, s.options.CountryCode = "", ""
	return s, nil
}

func (s *Service) newRunner(ctx context.Context, grant Grant) *runner {
	options := s.options
	options.Token, options.CountryCode = grant.Token, grant.CountryCode
	options.MaxResponseBytes, options.MaxAssignmentBytes = grant.MaxResponseBytes, grant.MaxAssignmentBytes
	r := &runner{
		ctx:         ctx,
		logger:      s.logger,
		options:     options,
		memory:      &s.memory,
		requestKey:  rand.Text(),
		router:      service.FromContext[A.Router](ctx),
		outbounds:   service.FromContext[A.OutboundManager](ctx),
		endpoints:   service.FromContext[A.EndpointManager](ctx),
		timeService: s.timeService,
		retryDelay:  defaultRetryDelay,
		retryBase:   retryBaseWait,
	}
	if r.timeService == nil {
		// Keep the runner's TLS clock private to evaluation.
		r.ctx = service.ExtendContext(ctx)
		opts := s.ntpOptions
		opts.Context = r.ctx
		if manager := service.FromContext[pause.Manager](r.ctx); manager != nil {
			r.clockPause = &clockPause{Manager: manager}
			opts.Context = service.ContextWith[pause.Manager](service.ExtendContext(r.ctx), r.clockPause)
		}
		clock := ntp.NewService(opts)
		r.clock, r.timeService = clock, clock
		service.MustRegister[ntp.TimeService](r.ctx, clock)
	}
	r.api = newAPIClient(r.ctx, s.control, r.timeService.TimeFunc(), options)
	r.attest = r.api.attest
	r.measure = r.measureOnce
	return r
}

func (s *runner) limits() bounds {
	return bounds{
		windows:           s.options.MaxWindows,
		attemptsPerWindow: s.options.MaxAttemptsPerWindow,
		responseBytes:     s.options.MaxResponseBytes,
		assignmentBytes:   s.options.MaxAssignmentBytes,
	}
}

// Start allows evaluation only after the box has started its outbounds.
func (s *Service) Start(stage A.StartStage) error {
	if stage != A.StartStateStarted {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ctx.Err() != nil {
		return os.ErrClosed
	}
	if s.done != nil {
		return nil
	}
	manager := service.FromContext[A.OutboundManager](s.ctx)
	control, found := manager.Outbound(s.options.ControlOutboundTag)
	if !found {
		return fmt.Errorf("control outbound %q is not declared in this config", s.options.ControlOutboundTag)
	}
	s.control = control
	s.timeService = service.FromContext[ntp.TimeService](s.ctx)
	if s.timeService == nil {
		server := M.ParseSocksaddr(s.options.NTPServer)
		ntpDialer, err := dialer.New(s.ctx, O.DialerOptions{}, server.IsDomain())
		if err != nil {
			return fmt.Errorf("build ntp dialer: %w", err)
		}
		s.ntpOptions = ntp.Options{Dialer: ntpDialer, Logger: s.logger, Server: server}
	}
	s.done = make(chan error, 1)
	go s.supervise()
	return nil
}

func (g *Grant) normalized() (Grant, error) {
	if g == nil {
		return Grant{}, nil
	}
	next := *g
	next.CountryCode = strings.ToUpper(g.CountryCode)
	next.ExpiresAt = g.ExpiresAt.UTC()
	switch {
	case next.Token == "" || !isCountryCode(next.CountryCode):
		return Grant{}, errors.New("invalid evaluation token or country")
	case next.MaxResponseBytes <= 0 || next.MaxAssignmentBytes <= 0:
		return Grant{}, errors.New("evaluation byte limits must be positive")
	case next.ExpiresAt.IsZero():
		return Grant{}, errors.New("evaluation grant requires an expiry")
	case !next.ExpiresAt.After(time.Now()):
		return Grant{}, nil
	}
	return next, nil
}

// Update copies the latest grant without waiting for the old run to stop.
// A nil, expired or invalid grant withdraws authorization. Identical updates
// retry after a state I/O failure and leave active or completed runs alone.
// Update is safe to call concurrently and returns os.ErrClosed after shutdown.
func (s *Service) Update(grant *Grant) error {
	next, err := grant.normalized()
	s.mu.Lock()
	if s.ctx.Err() != nil {
		s.mu.Unlock()
		return os.ErrClosed
	}
	previous := s.desired
	if next != previous {
		s.desired = next
		if s.cancelRun != nil {
			s.cancelRun()
		}
		select {
		case s.wake <- struct{}{}:
		default:
		}
	}
	s.mu.Unlock()

	switch {
	case err != nil:
		s.logger.Warn("outbound evaluation grant rejected: ", err)
	case grant != nil && next.Token == "":
		s.logger.Debug("outbound evaluation grant already expired")
	case next == previous:
		s.logger.Trace("outbound evaluation grant unchanged")
	case next.Token == "":
		s.logger.Info("outbound evaluation grant withdrawn")
	case previous.Token == "":
		s.logger.Debug("outbound evaluation grant received")
	case next.Token == previous.Token:
		s.logger.Debug("outbound evaluation grant updated; max_response_bytes=", next.MaxResponseBytes,
			", max_assignment_bytes=", next.MaxAssignmentBytes)
	default:
		s.logger.Debug("outbound evaluation grant replaced")
	}
	return err
}

func (s *Service) supervise() {
	defer close(s.done)
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-s.wake:
		}
		s.mu.Lock()
		// A second wake already belongs to the snapshot below.
		select {
		case <-s.wake:
		default:
		}
		g := s.desired
		if g.Token == "" || s.ctx.Err() != nil {
			s.mu.Unlock()
			continue
		}
		var ctx context.Context
		if g.ExpiresAt.IsZero() {
			ctx, s.cancelRun = context.WithCancel(s.ctx)
		} else {
			ctx, s.cancelRun = context.WithDeadline(s.ctx, g.ExpiresAt)
		}
		cancel := s.cancelRun
		s.mu.Unlock()

		err := s.evaluate(ctx, g)
		if ctx.Err() == context.DeadlineExceeded && s.ctx.Err() == nil {
			s.logger.Info("outbound evaluation grant expired")
		}
		s.mu.Lock()
		if errors.Is(err, errStateUnsaved) && ctx.Err() == nil {
			s.desired = Grant{}
		}
		cancel()
		s.cancelRun = nil
		if s.ctx.Err() != nil {
			s.done <- err
			s.mu.Unlock()
			return
		}
		s.mu.Unlock()
		if err != nil {
			s.logger.Warn("outbound evaluation stopped: ", err)
		}
	}
}

func (s *Service) evaluate(ctx context.Context, g Grant) error {
	path := s.options.StatePath
	if path != "" {
		dir, name := filepath.Split(path)
		resolved, err := filepath.EvalSymlinks(dir)
		if err != nil {
			return fmt.Errorf("%w: cannot resolve state directory", errStateUnsaved)
		}
		path = filepath.Join(resolved, name)
		release, err := s.claimState(ctx, path)
		if err != nil {
			return nil
		}
		defer release()
	}
	if ctx.Err() != nil {
		return nil
	}
	r := s.makeRunner(ctx, g)
	r.options.StatePath = path
	r.done = make(chan struct{})
	go r.run()
	select {
	case <-r.done:
	case <-ctx.Done():
	}
	err := r.stop()
	if r.clockDone != nil {
		// A replacement must wait for the first sync, but box shutdown must not.
		select {
		case <-r.clockDone:
		case <-s.ctx.Done():
		}
	}
	if r.stateFailed {
		return errors.Join(errStateUnsaved, err)
	}
	return err
}

func (r *runner) stop() error {
	err := r.closeAssignmentOutbounds()
	if r.done != nil {
		<-r.done
	}
	r.api.close()
	return err
}

// Close cancels evaluation and waits up to three seconds for cleanup.
func (s *Service) Close() error {
	s.closeOnce.Do(func() {
		s.mu.Lock()
		s.cancel()
		s.desired = Grant{}
		done := s.done
		s.mu.Unlock()
		if done != nil {
			select {
			case s.closeErr = <-done:
			case <-time.After(closeGracePeriod):
				s.logger.Warn("outbound evaluation did not stop within ", closeGracePeriod)
			}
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
	if !options.StartIdle && options.Token == "" {
		return errors.New("token is required")
	}
	if !options.StartIdle && !isCountryCode(options.CountryCode) {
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
