package outboundeval

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	A "github.com/sagernet/sing-box/adapter"
)

var errEmptyAttestation = errors.New("attestation carried no token")

const (
	attestAttempts        = 3
	submitAttempts        = 3
	defaultRetryDelay     = 2 * time.Second
	defaultMeasurementURL = "https://www.wikipedia.org/"
)

// windowTargets opens the eval targets one window measures through. release
// removes them and is non-nil even when opening fails.
type windowTargets func(ctx context.Context) (candidate, control A.Outbound, release func() error, err error)

// runAssignment fails at the first window it cannot attest, whether
// attestation fails or the assignment ends first, because the server refuses a
// report with an unattested window.
func (s *Service) runAssignment(ctx context.Context, targets windowTargets, assignment Assignment) (Report, error) {
	report := Report{
		ReportToken:    assignment.ReportToken,
		IdempotencyKey: assignment.ID,
		Windows:        make([]WindowReport, 0, len(assignment.Challenges)),
	}
	for _, challenge := range assignment.Challenges {
		window, err := s.runWindow(ctx, targets, assignment, challenge)
		if err != nil {
			return Report{}, err
		}
		report.Windows = append(report.Windows, window)
	}
	return report, nil
}

// runWindow measures through targets opened for the window alone, as a fresh
// session would: one an earlier window established could outlive a block on
// new connections.
func (s *Service) runWindow(
	ctx context.Context,
	targets windowTargets,
	assignment Assignment,
	challenge WindowChallenge,
) (window WindowReport, err error) {
	sample := assignment.Sample
	target := assignment.MeasurementURL
	if target == "" {
		target = defaultMeasurementURL
	}
	spacing := s.windowSpacing(sample)
	s.logger.Trace("outbound evaluation window starting; index=", challenge.WindowIndex,
		", spacing=", spacing, ", budget=", sample.windowDuration())
	// The spacing between windows precedes the window, so it is not charged
	// against the time the window has to measure in.
	if !sleepContext(ctx, spacing) {
		return WindowReport{}, fmt.Errorf("%w before window %d opened: %w",
			errAssignmentEnded, challenge.WindowIndex, ctx.Err())
	}
	windowCtx, cancel := context.WithTimeout(ctx, sample.windowDuration())
	defer cancel()

	attestation, err := s.attestWindow(windowCtx, challenge)
	if err != nil {
		if ctx.Err() != nil {
			return WindowReport{}, fmt.Errorf("%w while attesting window %d: %w",
				errAssignmentEnded, challenge.WindowIndex, ctx.Err())
		}
		return WindowReport{}, fmt.Errorf("%w: window %d: %w", errUnattestedWindow, challenge.WindowIndex, err)
	}
	// Targets start under the assignment's deadline, not the window's: one
	// slow to start then pads the window instead of failing the assignment.
	candidate, control, release, err := targets(ctx)
	defer func() {
		releaseErr := release()
		if releaseErr == nil {
			return
		}
		// A measured window is worth more than a clean teardown: measuring it
		// again would spend the user's data twice.
		if err == nil {
			s.logger.Warn("outbound evaluation targets were not cleanly removed: ", releaseErr)
			return
		}
		err = errors.Join(err, releaseErr)
	}()
	if err != nil {
		return WindowReport{}, fmt.Errorf("window %d: %w", challenge.WindowIndex, err)
	}
	window = WindowReport{
		AttestationToken:  attestation.Token,
		CandidateAttempts: make([]Attempt, 0, sample.AttemptsPerWindow),
		ControlAttempts:   make([]Attempt, 0, sample.AttemptsPerWindow),
	}
	windowMS := sample.windowDuration().Milliseconds()
	for attempt := range sample.AttemptsPerWindow {
		if windowCtx.Err() != nil {
			break
		}
		candidateAttempt, controlAttempt, err := s.measurePair(windowCtx, candidate, control, target)
		if err != nil {
			return WindowReport{}, err
		}
		for _, result := range []struct {
			role    string
			attempt *Attempt
		}{{"candidate", &candidateAttempt}, {"control", &controlAttempt}} {
			// The control API refuses a whole report over one attempt longer
			// than its window, and scheduling delay can push one cut off at the
			// deadline past it.
			result.attempt.ElapsedMS = min(result.attempt.ElapsedMS, windowMS)
			s.logger.Trace("outbound evaluation attempt; window=", challenge.WindowIndex,
				", target=", result.role, ", attempt=", attempt+1,
				", reachable=", result.attempt.Reachable, ", http_status=", result.attempt.HTTPStatus,
				", failure=", result.attempt.FailureCode, ", bytes=", result.attempt.BytesRead,
				", elapsed_ms=", result.attempt.ElapsedMS)
		}
		window.CandidateAttempts = append(window.CandidateAttempts, candidateAttempt)
		window.ControlAttempts = append(window.ControlAttempts, controlAttempt)
	}
	if missing := int(sample.AttemptsPerWindow) - len(window.CandidateAttempts); missing > 0 {
		s.logger.Debug("outbound evaluation window padded; index=", challenge.WindowIndex,
			", missing_pairs=", missing, ", failure=", failureWindowDeadline)
	}
	window = fillWindow(window, sample)
	window.ObservedAt = s.timeService.TimeFunc()().UTC()
	s.logger.Trace("outbound evaluation window completed; index=", challenge.WindowIndex,
		", candidate_attempts=", len(window.CandidateAttempts),
		", control_attempts=", len(window.ControlAttempts))
	return window, nil
}

// measurePair measures both eval targets at once. Measured one after the
// other, a candidate that times out would spend the window the control's
// attempts need, and the control's padded failures would turn the
// candidate's failure into an inconclusive window.
//
// The pair's worst case is saved as spent before it is measured, so a restart
// that cuts the pair short still counts it; measurePair measures nothing once
// the progress cannot be saved.
func (s *Service) measurePair(
	ctx context.Context,
	candidate, control A.Outbound,
	target string,
) (candidateAttempt, controlAttempt Attempt, err error) {
	worstCase := 2 * s.options.MaxResponseBytes
	s.spentBytes += worstCase
	if err := s.trySaveProgress(); err != nil {
		s.spentBytes -= worstCase
		return Attempt{}, Attempt{}, err
	}
	var wg sync.WaitGroup
	wg.Go(func() { controlAttempt = s.measure(ctx, control, target) })
	candidateAttempt = s.measure(ctx, candidate, target)
	wg.Wait()
	s.spentBytes += candidateAttempt.BytesRead + controlAttempt.BytesRead - worstCase
	return candidateAttempt, controlAttempt, s.trySaveProgress()
}

// windowSpacing is the wait before each of sample's windows.
func (s *Service) windowSpacing(sample SampleSpec) time.Duration {
	return max(sample.freshSessionDelay(), time.Duration(s.options.MinFreshSessionDelay))
}

// attestWindow proves the address this window measures from, retrying a failure
// a later attempt may clear.
func (s *Service) attestWindow(ctx context.Context, challenge WindowChallenge) (Attestation, error) {
	request := AttestationRequest{Challenge: challenge.Challenge}
	var err error
	for attempt := 1; attempt <= attestAttempts; attempt++ {
		s.logger.Trace("attesting outbound evaluation window; index=", challenge.WindowIndex,
			", attempt=", attempt, "/", attestAttempts)
		var attestation Attestation
		attestation, err = s.attest(ctx, request)
		if err == nil && attestation.Token == "" {
			err = errEmptyAttestation
		}
		if err == nil {
			s.logger.Trace("outbound evaluation attestation completed; index=", challenge.WindowIndex)
			return attestation, nil
		}
		var status apiError
		if errors.As(err, &status) && !status.retryable() {
			s.logger.Debug("outbound evaluation attestation rejected; index=", challenge.WindowIndex,
				", http_status=", status.status)
			return Attestation{}, err
		}
		s.logger.Debug("outbound evaluation attestation failed; index=", challenge.WindowIndex,
			", attempts_remaining=", attestAttempts-attempt, ": ", err)
		if attempt < attestAttempts && !sleepContext(ctx, s.retryDelay) {
			return Attestation{}, fmt.Errorf("%w (%w)", ctx.Err(), err)
		}
	}
	return Attestation{}, err
}

// fillWindow pads both eval targets up to the sample's width with
// window-deadline failures so the grid stays complete, and is a no-op for a
// window that ran every attempt.
func fillWindow(window WindowReport, sample SampleSpec) WindowReport {
	pad := func(attempts []Attempt) []Attempt {
		missing := max(int(sample.AttemptsPerWindow)-len(attempts), 0)
		return append(attempts, slices.Repeat([]Attempt{{FailureCode: failureWindowDeadline}}, missing)...)
	}
	window.CandidateAttempts = pad(window.CandidateAttempts)
	window.ControlAttempts = pad(window.ControlAttempts)
	return window
}
