package outboundeval

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/getlantern/common/backoff"
)

// clientExitCount is how many vantage points a client offers. A client is one
// device on one network, so a sample may never be spread across exits the way a
// proxy-pool runner's can.
const clientExitCount = 1

// retryBaseWait is the default base wait before retrying a cycle a later
// attempt may fix. The backoff jitters it and grows from there, up to the
// configured maximum.
const retryBaseWait = 30 * time.Second

var (
	errUnattestedWindow = errors.New("assignment has a window that could not be attested")
	errAssignmentEnded  = errors.New("assignment ended")
	// errStateUnsaved means the state file could not take the service's
	// progress, so a restart could not tell what it already spent.
	errStateUnsaved = errors.New("outbound evaluation progress could not be saved")
	// errReportRefused means the server refused a report for good. The server
	// checks a report's shape deterministically, so a report measured again
	// would be refused the same way.
	errReportRefused = errors.New("outbound evaluation report refused")
)

func (s *runner) run() {
	defer close(s.done)
	defer s.logger.Info("outbound evaluation runner stopped")
	if s.ctx.Err() != nil {
		return
	}
	if spent, err := s.restoreState(); err != nil {
		s.stateFailed = true
		return
	} else if spent {
		s.logger.Info("outbound evaluation token already used; requesting nothing")
		return
	}
	// The first sync's read ignores cancellation, so it runs beside the poll
	// wait rather than in the way of Close. The clock is closed only once
	// started, however the runner ends.
	synced, runEnded := make(chan struct{}), make(chan struct{})
	defer close(runEnded)
	if s.clock != nil {
		s.clockDone = make(chan struct{})
		go func() {
			defer close(s.clockDone)
			_ = s.clock.Start()
			close(synced)
			<-runEnded
			if p := s.clockPause; p != nil && p.callback != nil {
				p.UnregisterCallback(p.callback)
			}
			_ = s.clock.Close()
		}()
	} else {
		close(synced)
	}
	if !s.expiresAt.IsZero() {
		s.logger.Info("outbound evaluation runner started; resuming a saved assignment")
	} else {
		s.logger.Info("outbound evaluation runner started; first poll in ", time.Duration(s.options.PollInterval))
		if !sleepContext(s.ctx, time.Duration(s.options.PollInterval)) {
			return
		}
	}
	select {
	case <-synced:
	case <-s.ctx.Done():
		return
	}
	// A held report is submitted at least once even if the local clock says its
	// assignment expired.
	if s.report == nil && s.stopAtExpiry() {
		return
	}
	maxBackoff := time.Duration(s.options.MaxRetryBackoff)
	retries := backoff.NewExponentialBackoff(min(s.retryBase, maxBackoff), maxBackoff)
	for {
		err := s.runCycle()
		if errors.Is(err, errStateUnsaved) {
			s.stateFailed = true
			return
		}
		// A final response still spends the token if it races cancellation.
		if s.settled(err) {
			s.recordTokenSpent()
			return
		}
		if s.stopAtExpiry() || s.ctx.Err() != nil {
			return
		}
		waitCtx, cancel := s.untilExpiry()
		if retryableCycleError(err) {
			s.logger.Debug("outbound evaluation will retry: ", err)
			retries.Wait(waitCtx)
		} else {
			retries.Reset()
			if !errors.Is(err, ErrNoAssignment) {
				s.logger.Warn("outbound evaluation cycle failed: ", err)
			}
			wait := max(time.Duration(s.options.NoAssignmentInterval)-time.Since(s.lastAsk), 0)
			s.logger.Trace("next outbound evaluation poll in ", wait)
			sleepContext(waitCtx, wait)
		}
		cancel()
		if s.ctx.Err() != nil || s.stopAtExpiry() {
			return
		}
	}
}

// stopAtExpiry reports whether local assignment expiry stops the runner.
// It retains pending reports because the local clock may be wrong.
func (s *runner) stopAtExpiry() bool {
	if !s.expired() {
		return false
	}
	if s.report != nil {
		s.logger.Info("outbound evaluation assignment expired by the local clock; its report is kept for a later start")
		return true
	}
	s.logger.Info("outbound evaluation assignment expired")
	s.recordTokenSpent()
	return true
}

// restoreState reports whether the token is spent and resumes any unfinished assignment.
func (s *runner) restoreState() (spent bool, err error) {
	var saved *progress
	resume := func(current *state) {
		spent, saved = current.resume(tokenDigest(s.options.Token), progress{RequestKey: s.requestKey})
	}
	if path := s.options.StatePath; path != "" {
		removeStaleTemps(path)
		// Persist the key before any request can bind an assignment to it.
		err = updateState(path, resume)
	} else {
		resume(s.memory)
	}
	if err != nil || spent || saved == nil {
		return spent, err
	}
	s.requestKey = saved.RequestKey
	s.expiresAt = saved.ExpiresAt
	s.spentBytes = saved.SpentBytes
	s.report = saved.Report
	s.logger.Debug("outbound evaluation progress restored; spent_bytes=", s.spentBytes,
		", pending_report=", s.report != nil)
	return false, nil
}

func (s *runner) saveProgress() {
	if err := s.trySaveProgress(); err != nil {
		s.logger.Warn("save outbound evaluation progress: ", err)
	}
}

func (s *runner) trySaveProgress() error {
	saved := progress{
		RequestKey: s.requestKey,
		ExpiresAt:  s.expiresAt,
		SpentBytes: s.spentBytes,
		Report:     s.report,
	}
	if s.options.StatePath == "" {
		s.memory.save(tokenDigest(s.options.Token), saved)
		return nil
	}
	err := saveProgress(s.options.StatePath, s.options.Token, saved)
	if err != nil {
		return fmt.Errorf("%w: %w", errStateUnsaved, err)
	}
	return nil
}

func (s *runner) recordTokenSpent() {
	if s.options.StatePath == "" {
		s.memory.spend(tokenDigest(s.options.Token))
		s.memory.retire()
		return
	}
	if err := recordToken(s.options.StatePath, s.options.Token); err != nil {
		s.logger.Warn("record outbound evaluation token as used: ", err)
	}
}

// untilExpiry returns a context that ends with s.ctx or at the acquired
// assignment's expiry, whichever comes first.
func (s *runner) untilExpiry() (context.Context, context.CancelFunc) {
	if s.expiresAt.IsZero() {
		return context.WithCancel(s.ctx)
	}
	return context.WithTimeout(s.ctx, s.expiresAt.Sub(s.timeService.TimeFunc()()))
}

func (s *runner) expired() bool {
	return !s.expiresAt.IsZero() && !s.timeService.TimeFunc()().Before(s.expiresAt)
}

// settled reports whether the cycle that returned err settled the assignment for
// good, and logs how when it did.
func (s *runner) settled(err error) bool {
	var status apiError
	switch {
	case err == nil:
		s.logger.Info("outbound evaluation assignment completed")
	// Attestation is not bearer-authenticated, so its refusals say nothing about the runner or report token.
	case !errors.Is(err, errUnattestedWindow) && errors.As(err, &status) && status.final():
		s.logger.Info("outbound evaluation assignment finished or its token was refused: ", err)
	case errors.Is(err, errReportRefused):
		s.logger.Warn("outbound evaluation report refused: ", err)
	case errors.Is(err, ErrInvalidContract):
		s.logger.Warn("outbound evaluation assignment refused: ", err)
	default:
		return false
	}
	return true
}

func (s *runner) runCycle() error {
	if err := s.ctx.Err(); err != nil {
		return err
	}
	if s.report == nil {
		report, err := s.acquireAndMeasure()
		if err != nil {
			return err
		}
		s.report = &report
		// A restart resubmits it, so a report the server committed without its
		// response arriving is neither lost nor followed by fresh work.
		s.saveProgress()
	}
	err := s.submitReport(*s.report)
	// Only the server's acceptance or a non-retryable refusal settles a report;
	// Close and the local clock leave it for a restart.
	var answer apiError
	if err == nil || errors.As(err, &answer) && !answer.retryable() {
		s.report = nil
		if err != nil {
			return fmt.Errorf("%w: %w", errReportRefused, err)
		}
	}
	return err
}

func (s *runner) acquireAndMeasure() (Report, error) {
	s.logger.Trace("requesting outbound evaluation assignment")
	s.lastAsk = time.Now()
	assignment, err := s.api.acquire(s.options.Token, AssignmentRequest{
		CountryCode:    s.options.CountryCode,
		IdempotencyKey: s.requestKey,
		ExitCount:      clientExitCount,
	})
	if errors.Is(err, ErrNoAssignment) && !s.expiresAt.IsZero() {
		// The server replays an issued assignment before it looks for work, so
		// a 503 once one is held is an outage, not an empty queue.
		err = apiError{status: http.StatusServiceUnavailable}
	}
	if err != nil {
		if errors.Is(err, ErrNoAssignment) {
			s.logger.Debug("no outbound evaluation assignment available; next poll in ", time.Duration(s.options.NoAssignmentInterval))
		}
		return Report{}, err
	}
	s.expiresAt = assignment.ExpiresAt
	if err := s.trySaveProgress(); err != nil {
		return Report{}, err
	}

	now := s.timeService.TimeFunc()().UTC()
	limits := s.limits()
	limits.assignmentBytes -= s.spentBytes
	if err := assignment.validate(now, limits); err != nil {
		return Report{}, fmt.Errorf("validate assignment: %w", err)
	}
	// Measuring an assignment that expires before its last window opens would
	// spend the user's data on a report the server cannot accept.
	if spacing := time.Duration(len(assignment.Challenges)) * s.windowSpacing(assignment.Sample); !now.Add(spacing).Before(assignment.ExpiresAt) {
		return Report{}, fmt.Errorf("validate assignment: %w: it expires within the %s its windows' spacing takes",
			ErrInvalidContract, spacing)
	}
	s.logger.Info("outbound evaluation assignment acquired; windows=", len(assignment.Challenges),
		", attempts_per_target_per_window=", assignment.Sample.AttemptsPerWindow,
		", window_budget=", assignment.Sample.windowDuration(),
		", expires_in=", assignment.ExpiresAt.Sub(now))

	started := time.Now()
	report, err := s.measureAssignment(assignment)
	if err != nil {
		return Report{}, err
	}
	// Cancellation can leave a padded grid that must never be submitted.
	if err := s.ctx.Err(); err != nil {
		return Report{}, err
	}
	s.logger.Debug("outbound evaluation measurements completed; windows=", len(report.Windows),
		", elapsed=", time.Since(started))
	return report, nil
}

// submitReport makes up to submitAttempts attempts, retrying transient
// failures, and returns errAssignmentEnded once the assignment has expired,
// after which the server accepts no report. The first attempt goes out whatever
// the local clock says, since that clock may be wrong.
func (s *runner) submitReport(report Report) error {
	var err error
	for attempt := 1; attempt <= submitAttempts; attempt++ {
		if err := s.ctx.Err(); err != nil {
			return err
		}
		if attempt > 1 && s.expired() {
			return fmt.Errorf("%w: expired before its report was accepted", errAssignmentEnded)
		}
		s.logger.Trace("submitting outbound evaluation report; attempt=", attempt, "/", submitAttempts,
			", windows=", len(report.Windows))
		err = s.api.submit(s.options.Token, report)
		if err == nil {
			s.logger.Info("outbound evaluation report submitted successfully; windows=", len(report.Windows))
			return nil
		}
		if !retryableCycleError(err) {
			s.logger.Debug("outbound evaluation submission failed; retryable=false")
			return err
		}
		if attempt == submitAttempts {
			s.logger.Debug("outbound evaluation submission retries exhausted")
		} else {
			s.logger.Debug("outbound evaluation submission failed; retry in ", s.retryDelay)
			waitCtx, cancel := s.untilExpiry()
			sleepContext(waitCtx, s.retryDelay)
			cancel()
		}
	}
	return err
}

func retryableCycleError(err error) bool {
	if err == nil || errors.Is(err, ErrNoAssignment) ||
		errors.Is(err, ErrInvalidContract) || errors.Is(err, errUnattestedWindow) ||
		errors.Is(err, errAssignmentEnded) ||
		errors.Is(err, context.Canceled) {
		return false
	}
	var status apiError
	if errors.As(err, &status) {
		return status.retryable()
	}
	return true
}

// sleepContext waits out delay, or until ctx ends, and reports whether ctx is
// still live.
func sleepContext(ctx context.Context, delay time.Duration) bool {
	if delay > 0 {
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-ctx.Done():
		case <-timer.C:
		}
	}
	return ctx.Err() == nil
}
