package outboundeval

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	A "github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing/common/json/badoption"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/getlantern/lantern-box/option"
)

// testRetryBase is the retry backoff's base wait and its cap both, which holds
// every retry to [800ms, 1s]: the cap applies to the wait once jittered.
const testRetryBase = time.Second

// fixedTime and liveTime stand in for the box's time service, which Start
// resolves and these tests wire by hand.
type fixedTime struct{ at time.Time }

func (f fixedTime) TimeFunc() func() time.Time { return func() time.Time { return f.at } }

type liveTime struct{}

func (liveTime) TimeFunc() func() time.Time { return time.Now }

// controlAPI answers the acquire, attest and submit endpoints.
type controlAPI struct {
	mu            sync.Mutex
	acquireStatus int
	submitStatus  int
	// refuseSubmits is how many submissions are refused as unavailable before
	// submitStatus applies.
	refuseSubmits int
	assignment    func() Assignment
	submitted     []Report
}

func newControlAPI() *controlAPI {
	return &controlAPI{assignment: serverAssignment}
}

func (c *controlAPI) reports() []Report {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]Report(nil), c.submitted...)
}

func (c *controlAPI) handler(t *testing.T) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/assignments"):
			c.mu.Lock()
			status, assignment := c.acquireStatus, c.assignment
			c.mu.Unlock()
			if status != 0 {
				w.WriteHeader(status)
				return
			}
			writeAssignment(t, w, assignment())
		case strings.HasSuffix(r.URL.Path, "/attestations"):
			var request AttestationRequest
			require.NoError(t, json.NewDecoder(r.Body).Decode(&request))
			require.NoError(t, json.NewEncoder(w).Encode(Attestation{Token: "attested-" + request.Challenge}))
		case strings.HasSuffix(r.URL.Path, "/reports"):
			var report Report
			require.NoError(t, json.NewDecoder(r.Body).Decode(&report))
			c.mu.Lock()
			c.submitted = append(c.submitted, report)
			status := c.submitStatus
			if c.refuseSubmits > 0 {
				c.refuseSubmits--
				status = http.StatusServiceUnavailable
			}
			c.mu.Unlock()
			if status != 0 {
				w.WriteHeader(status)
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}
}

func reachableMeasure(context.Context, A.Outbound, string) Attempt {
	return Attempt{Reachable: true, HTTPStatus: http.StatusOK, BytesRead: 2048}
}

func TestRunCycleMeasuresAndSubmitsACompleteGrid(t *testing.T) {
	api := newControlAPI()
	s := wiredRunner(t, api.handler(t))
	s.measure = reachableMeasure

	assert.NoError(t, s.runCycle())

	reports := api.reports()
	require.Len(t, reports, 1)
	assignment := serverAssignment()
	requireCompleteGrid(t, reports[0], assignment.Sample)
	assert.Equal(t, assignment.ReportToken, reports[0].ReportToken)
	assert.Equal(t, assignment.ID, reports[0].IdempotencyKey, "the assignment identifies the report through its key")
}

// Every request a service makes names one acquisition, so a retried cycle is
// handed the assignment the server already issued.
func TestRunCycleAcquisitionKeys(t *testing.T) {
	for _, test := range []struct {
		name          string
		acquireStatus int
		wantErr       error
	}{
		{name: "completed"},
		{
			name: "acquisition retry", acquireStatus: http.StatusBadGateway,
			wantErr: apiError{status: http.StatusBadGateway},
		},
		{
			name: "rate limited", acquireStatus: http.StatusTooManyRequests,
			wantErr: apiError{status: http.StatusTooManyRequests},
		},
		{
			name: "no assignment", acquireStatus: http.StatusServiceUnavailable,
			wantErr: ErrNoAssignment,
		},
		{
			name: "refused", acquireStatus: http.StatusUnauthorized,
			wantErr: apiError{status: http.StatusUnauthorized},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			api := newControlAPI()
			handler := api.handler(t)
			var requests []AssignmentRequest
			s := wireRunner(t, testOptions(), func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/assignments" {
					var request AssignmentRequest
					require.NoError(t, json.NewDecoder(r.Body).Decode(&request))
					requests = append(requests, request)
					if len(requests) == 1 && test.acquireStatus != 0 {
						w.WriteHeader(test.acquireStatus)
						return
					}
				}
				handler(w, r)
			})

			require.ErrorIs(t, s.runCycle(), test.wantErr)
			require.NoError(t, s.runCycle())

			require.Len(t, requests, 2)
			for _, request := range requests {
				require.NotEmpty(t, request.IdempotencyKey)
				assert.LessOrEqual(t, len(request.IdempotencyKey), 128)
				assert.NotEqual(t, s.options.Token, request.IdempotencyKey)
			}
			assert.Equal(t, requests[0], requests[1])
		})
	}
	first, second := newTestRunner(t, testOptions()), newTestRunner(t, testOptions())
	assert.NotEqual(t, first.requestKey, second.requestKey,
		"separate services are separate acquisitions")
}

func TestRunCycleRefusesAnExpiryTheBoxsClockRejects(t *testing.T) {
	api := newControlAPI()
	s := wiredRunner(t, api.handler(t))
	s.timeService = fixedTime{at: time.Now().Add(time.Hour)}
	s.measure = reachableMeasure

	assert.ErrorIs(t, s.runCycle(), ErrInvalidContract)
	assert.Empty(t, api.reports())
}

// A window longer than the whole grid takes still measures every attempt: the
// window's duration is a budget, not a wait.
func TestRunCycleAcceptsAWindowLongerThanItNeeds(t *testing.T) {
	api := newControlAPI()
	api.assignment = func() Assignment {
		assignment := serverAssignment()
		assignment.Sample.WindowDurationSeconds = 120
		return assignment
	}
	s := wiredRunner(t, api.handler(t))
	s.measure = reachableMeasure

	require.NoError(t, s.runCycle())

	reports := api.reports()
	require.Len(t, reports, 1)
	requireCompleteGrid(t, reports[0], api.assignment().Sample)
	for _, window := range reports[0].Windows {
		for _, attempts := range [][]Attempt{window.CandidateAttempts, window.ControlAttempts} {
			for _, attempt := range attempts {
				assert.True(t, attempt.Reachable)
			}
		}
	}
}

func TestRunCycleMeasuresOnlyUntilTheAssignmentExpires(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		assignment := validAssignment()
		assignment.ExpiresAt = time.Now().Add(time.Second)
		assignment.Sample.WindowsPerExit = defaultMaxWindows
		// The windows' spacing fits the lease; the measuring does not.
		assignment.Sample.FreshSessionDelayMS = 100
		assignment.Challenges = make([]WindowChallenge, defaultMaxWindows)
		for i := range assignment.Challenges {
			assignment.Challenges[i] = WindowChallenge{WindowIndex: uint32(i), Challenge: "challenge"}
		}
		api := newControlAPI()
		api.assignment = func() Assignment { return assignment }
		s := wireRunner(t, testOptions(), api.handler(t))
		s.measure = func(ctx context.Context, _ A.Outbound, _ string) Attempt {
			<-ctx.Done()
			return Attempt{FailureCode: failureTimeout}
		}

		start := time.Now()
		require.ErrorIs(t, s.runCycle(), errAssignmentEnded)
		assert.Equal(t, time.Second, time.Since(start))

		assert.Empty(t, api.reports())
	})
}

func TestRunCycleResubmitsAFinishedReport(t *testing.T) {
	api := newControlAPI()
	api.refuseSubmits = 1
	s := wiredRunner(t, api.handler(t))
	s.measure = reachableMeasure

	assert.NoError(t, s.runCycle())

	reports := api.reports()
	require.Len(t, reports, 2, "a measured grid must not be dropped on one refusal")
	assert.Equal(t, reports[0].IdempotencyKey, reports[1].IdempotencyKey)
	assert.Equal(t, reports[0].Windows, reports[1].Windows)
}

func TestRunCycleResubmitsWithoutMeasuringAgain(t *testing.T) {
	api := newControlAPI()
	api.refuseSubmits = submitAttempts
	handler := api.handler(t)
	var acquired, measured atomic.Int64
	s := wireRunner(t, testOptions(), func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/assignments" {
			acquired.Add(1)
		}
		handler(w, r)
	})
	s.measure = func(ctx context.Context, out A.Outbound, target string) Attempt {
		measured.Add(1)
		return reachableMeasure(ctx, out, target)
	}

	require.ErrorIs(t, s.runCycle(), apiError{status: http.StatusServiceUnavailable})
	measuredOnce := measured.Load()
	require.NoError(t, s.runCycle())

	assert.EqualValues(t, 1, acquired.Load())
	assert.Equal(t, measuredOnce, measured.Load(), "a retried cycle measures nothing again")
	reports := api.reports()
	require.Len(t, reports, submitAttempts+1)
	assert.Equal(t, reports[0], reports[submitAttempts])
}

func TestRunCycleKeepsAnUnacceptedReportOnDisk(t *testing.T) {
	api := newControlAPI()
	api.refuseSubmits = submitAttempts
	options := testOptions()
	options.StatePath = filepath.Join(t.TempDir(), "state")
	s := wireRunner(t, options, api.handler(t))

	require.ErrorIs(t, s.runCycle(), apiError{status: http.StatusServiceUnavailable})

	spent, saved, err := loadToken(options.StatePath, options.Token)
	require.NoError(t, err)
	assert.False(t, spent)
	require.NotNil(t, saved, "a restart must find the report to resubmit")
	require.NotNil(t, saved.Report)
	assert.Equal(t, api.reports()[0], *saved.Report)
	assert.Equal(t, s.requestKey, saved.RequestKey)
	assert.False(t, s.expiresAt.IsZero())
	assert.True(t, saved.ExpiresAt.Equal(s.expiresAt))
	assert.Equal(t, s.spentBytes, saved.SpentBytes)
}

func TestRunCycleSavesTheDataSpentAsItMeasures(t *testing.T) {
	options := testOptions()
	options.StatePath = filepath.Join(t.TempDir(), "state")
	s := wireRunner(t, options, newControlAPI().handler(t))
	worstCase := 2 * s.options.MaxResponseBytes
	attest := s.attest
	var attested atomic.Bool
	s.attest = func(ctx context.Context, request AttestationRequest) (Attestation, error) {
		if !attested.Swap(true) {
			_, saved, err := loadToken(options.StatePath, options.Token)
			if assert.NoError(t, err) && assert.NotNil(t, saved, "a restart before the first pair resumes the assignment") {
				assert.False(t, s.expiresAt.IsZero())
				assert.True(t, saved.ExpiresAt.Equal(s.expiresAt))
				assert.Equal(t, s.requestKey, saved.RequestKey)
			}
		}
		return attest(ctx, request)
	}
	var calls atomic.Int64
	var savedDuring []int64
	s.measure = func(ctx context.Context, out A.Outbound, target string) Attempt {
		// Calls one and two are the first pair; the third starts the second.
		if call := calls.Add(1); call == 1 || call == 3 {
			_, saved, err := loadToken(options.StatePath, options.Token)
			if assert.NoError(t, err) && assert.NotNil(t, saved) {
				savedDuring = append(savedDuring, saved.SpentBytes)
			}
		}
		return reachableMeasure(ctx, out, target)
	}

	require.NoError(t, s.runCycle())

	assert.Equal(t, []int64{worstCase, 2*2048 + worstCase}, savedDuring,
		"a pair a restart cuts short counts at its worst; a finished one at what it read")
}

func skipUnlessDirectoryPermissionsBind(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("directory permissions do not stop this user's writes")
	}
}

// unwritableMidRun makes s's state directory unwritable once s attests its
// first window.
func unwritableMidRun(t *testing.T, s *testRunner) {
	attest := s.attest
	s.attest = func(ctx context.Context, request AttestationRequest) (Attestation, error) {
		dir := filepath.Dir(s.options.StatePath)
		require.NoError(t, os.Chmod(dir, 0o500))
		t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
		return attest(ctx, request)
	}
}

func TestRunStopsOnceItCannotSaveItsProgress(t *testing.T) {
	skipUnlessDirectoryPermissionsBind(t)
	synctest.Test(t, func(t *testing.T) {
		api := newControlAPI()
		handler, acquired, _ := countingAcquires(t, api.handler(t))
		s := startConfiguredRunner(t, handler, func(s *testRunner) {
			s.options.StatePath = filepath.Join(t.TempDir(), "state")
			unwritableMidRun(t, s)
		})

		select {
		case <-s.done:
		case <-time.After(time.Minute):
			t.Error("the runner went on without saving its progress")
		}
		assert.EqualValues(t, 1, acquired.Load(), "no assignment is requested again")
	})
}

func TestRunCycleStopsMeasuringOnceItCannotSaveItsProgress(t *testing.T) {
	skipUnlessDirectoryPermissionsBind(t)
	options := testOptions()
	options.StatePath = filepath.Join(t.TempDir(), "state")
	s := wireRunner(t, options, newControlAPI().handler(t))
	var measured atomic.Int64
	s.measure = func(ctx context.Context, out A.Outbound, target string) Attempt {
		measured.Add(1)
		return reachableMeasure(ctx, out, target)
	}
	unwritableMidRun(t, s)

	require.ErrorIs(t, s.runCycle(), errStateUnsaved)
	assert.Zero(t, measured.Load(), "nothing is spent that a restart could not count")
}

func TestRunResumesAnAcquisitionWhoseAnswerWasLost(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		statePath := filepath.Join(t.TempDir(), "state")
		require.NoError(t, saveProgress(statePath, testOptions().Token, progress{RequestKey: "kept-key"}))
		api := newControlAPI()
		handler, acquired, key := countingAcquires(t, api.handler(t))
		s := startTestRunnerAt(t, statePath, handler)
		synctest.Wait()
		time.Sleep(time.Duration(s.options.PollInterval))
		synctest.Wait()

		require.NotZero(t, acquired.Load())
		assert.Equal(t, "kept-key", key.Load(), "the server may already hold an assignment for the key")
	})
}

func TestRunCycleSendsNoReportCloseCutShort(t *testing.T) {
	api := newControlAPI()
	options := testOptions()
	options.StatePath = filepath.Join(t.TempDir(), "state")
	s := wireRunner(t, options, api.handler(t))
	// Closing once the last window is attested leaves a grid padded to size.
	last := fmt.Sprintf("challenge-%d", len(serverAssignment().Challenges)-1)
	s.attest = func(_ context.Context, request AttestationRequest) (Attestation, error) {
		if request.Challenge == last {
			s.cancel()
		}
		return Attestation{Token: "attested-" + request.Challenge}, nil
	}

	require.ErrorIs(t, s.runCycle(), context.Canceled)

	assert.Empty(t, api.reports())
	spent, saved, err := loadToken(options.StatePath, options.Token)
	require.NoError(t, err)
	assert.False(t, spent, "a token whose report was never measured is unused")
	require.NotNil(t, saved)
	assert.Nil(t, saved.Report)
}

func TestRunCycleStopsSubmittingAtExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		api := newControlAPI()
		api.submitStatus = http.StatusServiceUnavailable
		s := wireRunner(t, testOptions(), api.handler(t))
		s.retryDelay = time.Hour
		var expiresAt time.Time
		api.assignment = func() Assignment {
			assignment := serverAssignment()
			expiresAt = time.Now().Add(time.Minute)
			assignment.ExpiresAt = expiresAt
			return assignment
		}

		require.ErrorIs(t, s.runCycle(), errAssignmentEnded)

		assert.True(t, time.Now().Equal(expiresAt), "the retry wait ends at expiry")
		assert.Len(t, api.reports(), 1)
		assert.NotNil(t, s.report, "the local clock alone does not retire the report")
	})
}

func TestRunCycleKeepsTheDataBudgetAcrossMeasurements(t *testing.T) {
	const perAttempt = 7 << 20
	api := newControlAPI()
	options := testOptions()
	options.MaxAssignmentBytes = 32 << 20
	s := wireRunner(t, options, api.handler(t))
	var measured atomic.Int64
	s.measure = func(context.Context, A.Outbound, string) Attempt {
		measured.Add(1)
		return Attempt{Reachable: true, HTTPStatus: http.StatusOK, BytesRead: perAttempt}
	}
	s.attest = func(_ context.Context, request AttestationRequest) (Attestation, error) {
		if request.Challenge == "challenge-0" {
			return Attestation{Token: "attested"}, nil
		}
		return Attestation{}, errors.New("connection lost")
	}

	require.ErrorIs(t, s.runCycle(), errUnattestedWindow)
	spent := measured.Load()
	require.Positive(t, spent)

	assert.ErrorIs(t, s.runCycle(), ErrInvalidContract, "the first measurement left too little for a second")
	assert.Equal(t, spent, measured.Load())
}

func TestRunCycleRefusesAnAssignmentItsSpacingOutlasts(t *testing.T) {
	api := newControlAPI()
	api.assignment = func() Assignment {
		assignment := serverAssignment()
		assignment.ExpiresAt = time.Now().Add(50 * time.Second)
		return assignment
	}
	options := testOptions()
	options.MinFreshSessionDelay = badoption.Duration(30 * time.Second)
	s := wireRunner(t, options, api.handler(t))
	s.measure = func(context.Context, A.Outbound, string) Attempt {
		t.Error("an assignment that cannot finish must not be measured")
		return Attempt{}
	}

	assert.ErrorIs(t, s.runCycle(), ErrInvalidContract)
}

func TestRunCycleKeepsItsCredentialForSubmissionRetries(t *testing.T) {
	api := newControlAPI()
	api.refuseSubmits = 1
	handler := api.handler(t)
	var authorizations []string
	s := wiredRunner(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/reports") {
			authorizations = append(authorizations, r.Header.Get("Authorization"))
		}
		handler(w, r)
	})
	s.measure = reachableMeasure

	require.NoError(t, s.runCycle())

	assert.Equal(t, []string{"Bearer " + s.options.Token, "Bearer " + s.options.Token}, authorizations)
}

func TestRunCycleDoesNotSubmitUnattestedWindows(t *testing.T) {
	for _, test := range []struct {
		name string
		err  error
	}{
		{name: "attestation refused", err: apiError{status: http.StatusForbidden}},
		{name: "attestation failed", err: errors.New("connection lost")},
		{name: "empty attestation"},
	} {
		t.Run(test.name, func(t *testing.T) {
			api := newControlAPI()
			s := wiredRunner(t, api.handler(t))
			s.measure = reachableMeasure
			s.attest = func(_ context.Context, request AttestationRequest) (Attestation, error) {
				if request.Challenge == "challenge-0" {
					return Attestation{Token: "attested-first-window"}, nil
				}
				return Attestation{}, test.err
			}

			require.ErrorIs(t, s.runCycle(), errUnattestedWindow)
			assert.Empty(t, api.reports())
		})
	}
}

func TestRunCycleSubmitsAttestedDeadlineFailures(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		api := newControlAPI()
		s := wireRunner(t, testOptions(), api.handler(t))
		s.measure = func(ctx context.Context, _ A.Outbound, _ string) Attempt {
			<-ctx.Done()
			return Attempt{FailureCode: failureTimeout}
		}

		require.NoError(t, s.runCycle())

		reports := api.reports()
		require.Len(t, reports, 1)
		requireCompleteGrid(t, reports[0], serverAssignment().Sample)
		for _, window := range reports[0].Windows {
			require.NotEmpty(t, window.AttestationToken)
			for _, attempts := range [][]Attempt{window.CandidateAttempts, window.ControlAttempts} {
				assert.Equal(t, failureTimeout, attempts[0].FailureCode, "the deadline cut the first attempt short")
				for _, attempt := range attempts[1:] {
					assert.Equal(t, failureWindowDeadline, attempt.FailureCode)
				}
			}
		}
	})
}

func TestRunCycleGivesUpOnAReportAfterBoundedAttempts(t *testing.T) {
	api := newControlAPI()
	api.submitStatus = http.StatusServiceUnavailable
	s := wiredRunner(t, api.handler(t))
	s.measure = reachableMeasure

	assert.ErrorIs(t, s.runCycle(), apiError{status: http.StatusServiceUnavailable})
	assert.Len(t, api.reports(), submitAttempts)
}

func TestRunCycleErrors(t *testing.T) {
	for name, test := range map[string]struct {
		acquireStatus int
		submitStatus  int
		acquired      bool
		assignment    func() Assignment
		want          error
	}{
		"nothing to measure": {acquireStatus: http.StatusServiceUnavailable, want: ErrNoAssignment},
		"outage once acquired": {
			acquireStatus: http.StatusServiceUnavailable, acquired: true,
			want: apiError{status: http.StatusServiceUnavailable},
		},
		"credential refused": {acquireStatus: http.StatusUnauthorized, want: apiError{status: http.StatusUnauthorized}},
		"bad request":        {acquireStatus: http.StatusBadRequest, want: apiError{status: http.StatusBadRequest}},
		"server trouble":     {acquireStatus: http.StatusInternalServerError, want: apiError{status: http.StatusInternalServerError}},
		"rate limited":       {acquireStatus: http.StatusTooManyRequests, want: apiError{status: http.StatusTooManyRequests}},
		"submit refused":     {submitStatus: http.StatusBadRequest, want: errReportRefused},
		"submit conflict":    {submitStatus: http.StatusConflict, want: apiError{status: http.StatusConflict}},
		"assignment without a pair": {
			assignment: func() Assignment {
				assignment := serverAssignment()
				assignment.Control = nil
				return assignment
			},
			want: ErrInvalidContract,
		},
		"assignment beyond local bounds": {
			assignment: func() Assignment {
				assignment := serverAssignment()
				assignment.Sample.WindowsPerExit = defaultMaxWindows + 1
				return assignment
			},
			want: ErrInvalidContract,
		},
	} {
		t.Run(name, func(t *testing.T) {
			api := newControlAPI()
			api.acquireStatus = test.acquireStatus
			api.submitStatus = test.submitStatus
			if test.assignment != nil {
				api.assignment = test.assignment
			}
			s := wiredRunner(t, api.handler(t))
			s.measure = reachableMeasure
			if test.acquired {
				s.expiresAt = time.Now().Add(time.Hour)
			}

			assert.ErrorIs(t, s.runCycle(), test.want)
		})
	}
}

func TestRunCycleStopsWhenClosing(t *testing.T) {
	api := newControlAPI()
	api.acquireStatus = http.StatusInternalServerError
	s := wiredRunner(t, api.handler(t))

	s.cancel()
	assert.ErrorIs(t, s.runCycle(), context.Canceled)
}

type cancellationTransport struct {
	http.RoundTripper
	path    string
	started chan struct{}
}

func (t cancellationTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	if request.URL.Path != t.path {
		return t.RoundTripper.RoundTrip(request)
	}
	close(t.started)
	<-request.Context().Done()
	return nil, request.Context().Err()
}

func TestCloseCancelsCycleAPIRequests(t *testing.T) {
	for _, path := range []string{"/assignments", "/reports"} {
		t.Run(path, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				api := newControlAPI()
				s := wireRunner(t, testOptions(), api.handler(t))
				started := make(chan struct{})
				s.api.http.Transport = cancellationTransport{
					RoundTripper: s.api.http.Transport, path: path, started: started,
				}
				done := make(chan error, 1)
				go func() { done <- s.runCycle() }()
				<-started

				require.NoError(t, s.Close())

				require.ErrorIs(t, <-done, context.Canceled)
				assert.Empty(t, api.reports())
			})
		})
	}
}

func TestRetryableCycleError(t *testing.T) {
	for name, test := range map[string]struct {
		err  error
		want bool
	}{
		"success":           {},
		"no assignment":     {err: ErrNoAssignment},
		"invalid contract":  {err: ErrInvalidContract},
		"unattested window": {err: errUnattestedWindow},
		"assignment ended":  {err: errAssignmentEnded},
		"canceled":          {err: context.Canceled},
		"refused":           {err: apiError{status: http.StatusUnauthorized}},
		"rate limited":      {err: apiError{status: http.StatusTooManyRequests}, want: true},
		"unavailable":       {err: apiError{status: http.StatusServiceUnavailable}, want: true},
		"request deadline":  {err: context.DeadlineExceeded, want: true},
		"transport error":   {err: errors.New("connection lost"), want: true},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, test.want, retryableCycleError(test.err))
			if test.err != nil {
				assert.Equal(t, test.want, retryableCycleError(fmt.Errorf("cycle: %w", test.err)))
			}
		})
	}
}

// handlerTransport answers a request in the goroutine that made it. A synctest
// bubble advances its clock only while every goroutine in it is durably
// blocked, which a goroutine waiting on a real network never is.
type handlerTransport struct {
	handler http.Handler
}

func (h handlerTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	response := httptest.NewRecorder()
	h.handler.ServeHTTP(response, request)
	return response.Result(), nil
}

// closingTransport cancels the service's context as a request goes out,
// failing it the way a real transport fails a cancelled request.
type closingTransport struct{ close func() }

func (c closingTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	c.close()
	<-request.Context().Done()
	return nil, request.Context().Err()
}

// wireRunner is a service wired as Start would wire it, answering the control
// API in the goroutine that called it, without the cycle loop running.
func wireRunner(t *testing.T, options option.OutboundEvalServiceOptions, handler http.HandlerFunc) *testRunner {
	t.Helper()
	s := newTestRunner(t, options)
	s.outbounds = &assignmentTestManager{outbounds: map[string]A.Outbound{}}
	s.api = newAPIClient(s.ctx, nil, time.Now, s.options)
	s.api.http.Transport = handlerTransport{handler: handler}
	s.attest = s.api.attest
	s.measure = reachableMeasure
	return s
}

func startTestRunner(t *testing.T, handler http.HandlerFunc) *testRunner {
	t.Helper()
	return startTestRunnerAt(t, "", handler)
}

func startTestRunnerAt(t *testing.T, statePath string, handler http.HandlerFunc) *testRunner {
	t.Helper()
	return startConfiguredRunner(t, handler, func(s *testRunner) { s.options.StatePath = statePath })
}

// startConfiguredRunner starts a test runner after configure has adjusted it.
func startConfiguredRunner(t *testing.T, handler http.HandlerFunc, configure func(*testRunner)) *testRunner {
	t.Helper()
	options := testOptions()
	options.PollInterval = badoption.Duration(10 * time.Second)
	options.NoAssignmentInterval = badoption.Duration(3 * time.Second)
	options.MaxRetryBackoff = badoption.Duration(testRetryBase)
	s := wireRunner(t, options, handler)
	s.retryBase = testRetryBase
	configure(s)
	s.done = make(chan struct{})
	go s.run()
	return s
}

func TestRunPollsWhileThereIsNothingToMeasure(t *testing.T) {
	for name, status := range map[string]int{
		"no assignment": http.StatusServiceUnavailable,
		"bad request":   http.StatusBadRequest,
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var acquired atomic.Int64
				startTestRunner(t, func(w http.ResponseWriter, _ *http.Request) {
					acquired.Add(1)
					w.WriteHeader(status)
				})
				synctest.Wait()
				time.Sleep(10*time.Second - time.Nanosecond)
				synctest.Wait()
				assert.Zero(t, acquired.Load())
				time.Sleep(time.Nanosecond)
				synctest.Wait()
				require.EqualValues(t, 1, acquired.Load())

				time.Sleep(3*time.Second - time.Nanosecond)
				synctest.Wait()
				assert.EqualValues(t, 1, acquired.Load())
				time.Sleep(time.Nanosecond)
				synctest.Wait()
				assert.EqualValues(t, 2, acquired.Load())
			})
		})
	}
}

func TestRunStopsOnceItsAssignmentIsDone(t *testing.T) {
	for name, test := range map[string]struct {
		acquireStatus, submitStatus int
		assignment                  func() Assignment
		reported                    int
	}{
		"report accepted":                          {reported: 1},
		"token refused":                            {acquireStatus: http.StatusUnauthorized},
		"assignment finished":                      {acquireStatus: http.StatusForbidden},
		"report refused":                           {submitStatus: http.StatusForbidden, reported: 1},
		"acquisition key bound to another request": {acquireStatus: http.StatusConflict},
		"report key bound to another report":       {submitStatus: http.StatusConflict, reported: 1},
		"assignment invalid": {assignment: func() Assignment {
			assignment := serverAssignment()
			assignment.Sample.WindowsPerExit = defaultMaxWindows + 1
			return assignment
		}},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				api := newControlAPI()
				api.acquireStatus = test.acquireStatus
				api.submitStatus = test.submitStatus
				if test.assignment != nil {
					api.assignment = test.assignment
				}
				handler := api.handler(t)
				var acquired atomic.Int64
				statePath := filepath.Join(t.TempDir(), "state")
				s := startTestRunnerAt(t, statePath, func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == "/assignments" {
						acquired.Add(1)
					}
					handler(w, r)
				})
				// The first request goes out at 10s; the sample's spacing makes the
				// run last a few milliseconds more.
				time.Sleep(11 * time.Second)
				synctest.Wait()

				select {
				case <-s.done:
				default:
					t.Fatal("the runner did not stop")
				}
				assert.EqualValues(t, 1, acquired.Load())
				assert.Len(t, api.reports(), test.reported)
				recorded, err := tokenRecorded(statePath, s.options.Token)
				require.NoError(t, err)
				assert.True(t, recorded, "a finished token is recorded")
			})
		})
	}
}

// A cycle that fails after acquiring is retried with the same request, and the
// runner stops once the assignment expires even while the server keeps failing.
func TestRunRetriesItsAssignmentUntilItExpires(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		expiresAt := time.Now().Add(15 * time.Second)
		api := newControlAPI()
		api.assignment = func() Assignment {
			assignment := serverAssignment()
			assignment.ExpiresAt = expiresAt
			return assignment
		}
		handler := api.handler(t)
		var requests []AssignmentRequest
		statePath := filepath.Join(t.TempDir(), "state")
		s := startTestRunnerAt(t, statePath, func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/assignments":
				var request AssignmentRequest
				require.NoError(t, json.NewDecoder(r.Body).Decode(&request))
				requests = append(requests, request)
				if len(requests) > 1 {
					w.WriteHeader(http.StatusBadGateway)
					return
				}
			case "/attestations":
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			handler(w, r)
		})
		time.Sleep(time.Until(expiresAt) - time.Nanosecond)
		synctest.Wait()
		select {
		case <-s.done:
			t.Fatal("the runner stopped before its assignment expired")
		default:
		}

		time.Sleep(2 * time.Second)
		synctest.Wait()
		select {
		case <-s.done:
		default:
			t.Fatal("the runner outlived its assignment")
		}
		require.Greater(t, len(requests), 2)
		for _, request := range requests[1:] {
			assert.Equal(t, requests[0], request)
		}
		assert.Empty(t, api.reports())
		recorded, err := tokenRecorded(statePath, s.options.Token)
		require.NoError(t, err)
		assert.True(t, recorded, "an expired token is recorded")
	})
}

func TestRunBackoffRetriesWithoutWaitingForTheNoAssignmentInterval(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		api := newControlAPI()
		handler := api.handler(t)
		var acquired atomic.Int64
		var requests []AssignmentRequest
		s := startTestRunner(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/assignments" {
				var request AssignmentRequest
				require.NoError(t, json.NewDecoder(r.Body).Decode(&request))
				requests = append(requests, request)
				if acquired.Add(1) == 1 {
					w.WriteHeader(http.StatusBadGateway)
					return
				}
			}
			handler(w, r)
		})
		synctest.Wait()
		time.Sleep(10 * time.Second)
		synctest.Wait()
		require.EqualValues(t, 1, acquired.Load())

		// Jitter lands the retry in the last fifth of the capped wait, before the
		// no-assignment interval would otherwise start the next cycle.
		time.Sleep(testRetryBase*4/5 - time.Nanosecond)
		synctest.Wait()
		require.EqualValues(t, 1, acquired.Load())
		time.Sleep(testRetryBase/5 + time.Nanosecond)
		synctest.Wait()
		require.EqualValues(t, 2, acquired.Load())

		time.Sleep(time.Second)
		synctest.Wait()
		select {
		case <-s.done:
		default:
			t.Fatal("the runner did not stop after its retried cycle completed")
		}
		assert.Len(t, api.reports(), 1)
		assert.Equal(t, requests[0], requests[1])
	})
}

// The next request is spaced from the previous one, so time a cycle spent
// counts toward the wait, and a cycle that outlasts the interval is followed
// by the next request at once.
func TestRunSpacesRequestsFromTheLastOne(t *testing.T) {
	for name, test := range map[string]struct {
		cycle, wait time.Duration
	}{
		"shorter than the interval": {cycle: 2 * time.Second, wait: time.Second},
		"longer than the interval":  {cycle: 12 * time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var acquired atomic.Int64
				startTestRunner(t, func(w http.ResponseWriter, _ *http.Request) {
					if acquired.Add(1) == 1 {
						time.Sleep(test.cycle)
					}
					w.WriteHeader(http.StatusServiceUnavailable)
				})
				synctest.Wait()
				time.Sleep(10 * time.Second)
				synctest.Wait()
				require.EqualValues(t, 1, acquired.Load())
				time.Sleep(test.cycle)
				synctest.Wait()
				if test.wait > 0 {
					assert.EqualValues(t, 1, acquired.Load())
					time.Sleep(test.wait - time.Nanosecond)
					synctest.Wait()
					assert.EqualValues(t, 1, acquired.Load())
					time.Sleep(time.Nanosecond)
					synctest.Wait()
				}
				assert.EqualValues(t, 2, acquired.Load())
			})
		})
	}
}

func TestRunStopsWhileWaiting(t *testing.T) {
	for _, retrying := range []bool{false, true} {
		t.Run(fmt.Sprintf("retrying=%t", retrying), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var acquired atomic.Int64
				statePath := filepath.Join(t.TempDir(), "state")
				s := startTestRunnerAt(t, statePath, func(w http.ResponseWriter, _ *http.Request) {
					acquired.Add(1)
					w.WriteHeader(http.StatusBadGateway)
				})
				if retrying {
					time.Sleep(10 * time.Second)
				}
				synctest.Wait()
				if retrying {
					require.EqualValues(t, 1, acquired.Load())
				} else {
					require.Zero(t, acquired.Load())
				}
				require.NoError(t, s.Close())
				select {
				case <-s.done:
				default:
					t.Fatal("the runner did not stop")
				}
				recorded, err := tokenRecorded(statePath, s.options.Token)
				require.NoError(t, err)
				assert.False(t, recorded, "a token the box closed on is not spent")
			})
		})
	}
}

func TestRunRecordsAReportAcceptedWhileClosing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		api := newControlAPI()
		handler := api.handler(t)
		statePath := filepath.Join(t.TempDir(), "state")
		var closing context.CancelFunc
		s := startConfiguredRunner(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/reports" {
				closing()
			}
			handler(w, r)
		}, func(s *testRunner) {
			s.options.StatePath = statePath
			closing = s.cancel
		})
		time.Sleep(11 * time.Second)
		synctest.Wait()

		<-s.done
		require.Len(t, api.reports(), 1)
		recorded, err := tokenRecorded(statePath, s.options.Token)
		require.NoError(t, err)
		assert.True(t, recorded, "an accepted report spends the token")
	})
}

func TestRunRetriesWithinAShortBackoffCap(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const maxBackoff = 100 * time.Millisecond
		api := newControlAPI()
		handler := api.handler(t)
		var acquired atomic.Int64
		startConfiguredRunner(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/assignments" && acquired.Add(1) == 1 {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			handler(w, r)
		}, func(s *testRunner) { s.options.MaxRetryBackoff = badoption.Duration(maxBackoff) })
		time.Sleep(10 * time.Second)
		synctest.Wait()
		require.EqualValues(t, 1, acquired.Load())

		time.Sleep(maxBackoff)
		synctest.Wait()
		assert.EqualValues(t, 2, acquired.Load())
	})
}

type fakeClock struct{ closed atomic.Bool }

func (*fakeClock) Start() error   { return nil }
func (c *fakeClock) Close() error { c.closed.Store(true); return nil }

func TestRunStopsItsClockOnceDone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		clock := &fakeClock{}
		s := startConfiguredRunner(t, newControlAPI().handler(t), func(s *testRunner) { s.clock = clock })
		time.Sleep(11 * time.Second)
		synctest.Wait()

		<-s.done
		synctest.Wait()
		assert.True(t, clock.closed.Load())
	})
}

type blockingClock struct {
	fakeClock
	release chan struct{}
}

func (c *blockingClock) Start() error { <-c.release; return nil }

func TestRunStopsAClockItsCloseInterrupted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		clock := &blockingClock{release: make(chan struct{})}
		s := startConfiguredRunner(t, newControlAPI().handler(t), func(s *testRunner) { s.clock = clock })
		synctest.Wait()

		require.NoError(t, s.Close())
		close(clock.release)
		synctest.Wait()

		assert.True(t, clock.closed.Load())
	})
}

// countingAcquires wraps handler, counting acquisitions and keeping the last
// one's idempotency key.
func countingAcquires(t *testing.T, handler http.HandlerFunc) (http.HandlerFunc, *atomic.Int64, *atomic.Value) {
	var acquired atomic.Int64
	var key atomic.Value
	return func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/assignments" {
			var request AssignmentRequest
			require.NoError(t, json.NewDecoder(r.Body).Decode(&request))
			key.Store(request.IdempotencyKey)
			acquired.Add(1)
		}
		handler(w, r)
	}, &acquired, &key
}

func TestRunResubmitsAReportKeptBeforeARestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		statePath := filepath.Join(t.TempDir(), "state")
		kept := testProgress(time.Now().Add(time.Minute))
		require.NoError(t, saveProgress(statePath, testOptions().Token, kept))
		api := newControlAPI()
		handler, acquired, _ := countingAcquires(t, api.handler(t))
		start := time.Now()
		s := startConfiguredRunner(t, handler, func(s *testRunner) {
			s.options.StatePath = statePath
			s.measure = func(context.Context, A.Outbound, string) Attempt {
				t.Error("a kept report must not be measured again")
				return Attempt{}
			}
		})
		synctest.Wait()

		<-s.done
		assert.Less(t, time.Since(start), time.Duration(s.options.PollInterval), "a kept report skips the poll wait")
		assert.Zero(t, acquired.Load())
		require.Equal(t, []Report{*kept.Report}, api.reports())
		spent, saved, err := loadToken(statePath, s.options.Token)
		require.NoError(t, err)
		assert.True(t, spent)
		assert.Nil(t, saved)
	})
}

func TestRunSpendsATokenWhoseKeptReportTheServerRefuses(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		statePath := filepath.Join(t.TempDir(), "state")
		require.NoError(t, saveProgress(statePath, testOptions().Token, testProgress(time.Now().Add(time.Minute))))
		api := newControlAPI()
		api.submitStatus = http.StatusForbidden
		s := startTestRunnerAt(t, statePath, api.handler(t))
		synctest.Wait()

		<-s.done
		assert.Len(t, api.reports(), 1)
		recorded, err := tokenRecorded(statePath, s.options.Token)
		require.NoError(t, err)
		assert.True(t, recorded)
	})
}

func TestRunKeepsAReportItsCloseInterrupted(t *testing.T) {
	for name, expiresIn := range map[string]time.Duration{
		"live":                       2 * time.Hour,
		"expired by the local clock": -time.Minute,
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				statePath := filepath.Join(t.TempDir(), "state")
				kept := testProgress(time.Now().Add(expiresIn))
				require.NoError(t, saveProgress(statePath, testOptions().Token, kept))
				_, before, err := loadToken(statePath, testOptions().Token)
				require.NoError(t, err)
				time.Sleep(time.Hour)
				s := startConfiguredRunner(t, newControlAPI().handler(t), func(s *testRunner) {
					s.options.StatePath = statePath
					s.api.http.Transport = closingTransport{close: s.cancel}
				})
				synctest.Wait()

				<-s.done
				spent, saved, err := loadToken(statePath, s.options.Token)
				require.NoError(t, err)
				assert.False(t, spent, "Close is no answer from the server")
				require.NotNil(t, saved)
				assert.Equal(t, kept.Report, saved.Report)
				assert.True(t, saved.SavedAt.Equal(before.SavedAt), "a start does not extend the progress's retention")
			})
		})
	}
}

func TestRunSpendsATokenWhoseUnmeasuredAssignmentExpired(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		statePath := filepath.Join(t.TempDir(), "state")
		kept := progress{RequestKey: "kept-key", ExpiresAt: time.Now().Add(-time.Minute)}
		require.NoError(t, saveProgress(statePath, testOptions().Token, kept))
		api := newControlAPI()
		handler, acquired, _ := countingAcquires(t, api.handler(t))
		s := startTestRunnerAt(t, statePath, handler)
		synctest.Wait()

		<-s.done
		assert.Zero(t, acquired.Load())
		recorded, err := tokenRecorded(statePath, s.options.Token)
		require.NoError(t, err)
		assert.True(t, recorded)
	})
}

func TestRunLetsTheServerRetireAReportItsClockCallsExpired(t *testing.T) {
	for name, test := range map[string]struct {
		submitStatus int
		spent        bool
	}{
		"accepted":    {spent: true},
		"refused":     {submitStatus: http.StatusForbidden, spent: true},
		"unavailable": {submitStatus: http.StatusServiceUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				statePath := filepath.Join(t.TempDir(), "state")
				kept := testProgress(time.Now().Add(-time.Minute))
				require.NoError(t, saveProgress(statePath, testOptions().Token, kept))
				api := newControlAPI()
				api.submitStatus = test.submitStatus
				s := startTestRunnerAt(t, statePath, api.handler(t))
				synctest.Wait()

				<-s.done
				assert.Len(t, api.reports(), 1, "the local clock may be wrong, so the server is asked")
				spent, saved, err := loadToken(statePath, s.options.Token)
				require.NoError(t, err)
				assert.Equal(t, test.spent, spent)
				if !test.spent {
					require.NotNil(t, saved)
					assert.Equal(t, kept.Report, saved.Report, "only the server's answer retires a report")
				}
			})
		})
	}
}

func TestRunResumesAnAssignmentAcquiredBeforeARestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		statePath := filepath.Join(t.TempDir(), "state")
		kept := progress{RequestKey: "kept-key", ExpiresAt: time.Now().Add(time.Hour), SpentBytes: math.MaxInt64 / 2}
		require.NoError(t, saveProgress(statePath, testOptions().Token, kept))
		api := newControlAPI()
		handler, acquired, key := countingAcquires(t, api.handler(t))
		start := time.Now()
		s := startConfiguredRunner(t, handler, func(s *testRunner) {
			s.options.StatePath = statePath
			s.measure = func(context.Context, A.Outbound, string) Attempt {
				t.Error("an assignment past its data budget must not be measured")
				return Attempt{}
			}
		})
		synctest.Wait()

		<-s.done
		assert.Less(t, time.Since(start), time.Duration(s.options.PollInterval), "a held assignment skips the poll wait")
		require.EqualValues(t, 1, acquired.Load())
		assert.Equal(t, "kept-key", key.Load(), "the server hands back the assignment the key already holds")
		assert.Empty(t, api.reports())
		recorded, err := tokenRecorded(statePath, s.options.Token)
		require.NoError(t, err)
		assert.True(t, recorded, "the data spent before the restart still counts")
	})
}

func TestRunRequestsNothingWhenItsStateIsUnusable(t *testing.T) {
	for name, statePath := range map[string]func(t *testing.T) string{
		"unreadable": func(t *testing.T) string {
			path := filepath.Join(t.TempDir(), "state")
			require.NoError(t, os.Mkdir(path, 0o700))
			return path
		},
		"undecodable": func(t *testing.T) string {
			path := filepath.Join(t.TempDir(), "state")
			require.NoError(t, os.WriteFile(path, []byte("not json"), 0o600))
			return path
		},
		"in a missing directory": func(t *testing.T) string {
			return filepath.Join(t.TempDir(), "missing", "state")
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var acquired atomic.Int64
				s := startTestRunnerAt(t, statePath(t), func(w http.ResponseWriter, _ *http.Request) {
					acquired.Add(1)
					w.WriteHeader(http.StatusServiceUnavailable)
				})
				synctest.Wait()

				select {
				case <-s.done:
				default:
					t.Error("the runner went on without a usable state file")
				}
				assert.Zero(t, acquired.Load())
			})
		})
	}
}

func TestRestoreStateClearsStaleTempsForASpentToken(t *testing.T) {
	options := testOptions()
	options.StatePath = filepath.Join(t.TempDir(), "state")
	require.NoError(t, recordToken(options.StatePath, options.Token))
	temp, err := os.CreateTemp(filepath.Dir(options.StatePath), tempPrefix(options.StatePath)+"*")
	require.NoError(t, err)
	require.NoError(t, temp.Close())
	s := wireRunner(t, options, newControlAPI().handler(t))

	spent, err := s.restoreState()

	require.NoError(t, err)
	assert.True(t, spent)
	assert.NoFileExists(t, temp.Name())
}

func TestRunRetiresProgressPastItsRetention(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		statePath := filepath.Join(t.TempDir(), "state")
		require.NoError(t, saveProgress(statePath, testOptions().Token, testProgress(time.Now().Add(time.Hour))))
		age(t, statePath, testOptions().Token)
		api := newControlAPI()
		s := startTestRunnerAt(t, statePath, api.handler(t))
		synctest.Wait()

		<-s.done
		assert.Empty(t, api.reports(), "a start does not revive progress its retention retired")
		recorded, err := tokenRecorded(statePath, s.options.Token)
		require.NoError(t, err)
		assert.True(t, recorded)
	})
}

func TestRunStopsOnceItsReportIsRefused(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		statePath := filepath.Join(t.TempDir(), "state")
		api := newControlAPI()
		handler := api.handler(t)
		var acquired, submitted atomic.Int64
		s := startTestRunnerAt(t, statePath, func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/assignments":
				acquired.Add(1)
			case "/reports":
				submitted.Add(1)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			handler(w, r)
		})

		select {
		case <-s.done:
		case <-time.After(time.Minute):
			t.Fatal("the runner did not stop")
		}
		assert.EqualValues(t, 1, acquired.Load(), "a refused report must not be measured again")
		assert.EqualValues(t, 1, submitted.Load())
		spent, saved, err := loadToken(statePath, s.options.Token)
		require.NoError(t, err)
		assert.True(t, spent)
		assert.Nil(t, saved)
	})
}

func TestRunRequestsNothingForARecordedToken(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		statePath := filepath.Join(t.TempDir(), "state")
		require.NoError(t, recordToken(statePath, testOptions().Token))
		var acquired atomic.Int64
		s := startTestRunnerAt(t, statePath, func(w http.ResponseWriter, _ *http.Request) {
			acquired.Add(1)
			w.WriteHeader(http.StatusServiceUnavailable)
		})
		synctest.Wait()

		select {
		case <-s.done:
		default:
			t.Fatal("the runner did not stop")
		}
		time.Sleep(time.Hour)
		synctest.Wait()
		assert.Zero(t, acquired.Load())
	})
}

func TestSleepContextReportsCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	assert.True(t, sleepContext(ctx, 0))
	assert.True(t, sleepContext(ctx, time.Millisecond))
	cancel()
	assert.False(t, sleepContext(ctx, 0))
	assert.False(t, sleepContext(ctx, time.Minute))
}

// Attestation is not bearer-authenticated, so its refusal says nothing about
// the runner's token, and the runner polls again after the no-assignment
// interval.
func TestRunRetriesAfterARefusedAttestation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		api := newControlAPI()
		handler := api.handler(t)
		var acquired atomic.Int64
		s := startTestRunner(t, func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/assignments":
				acquired.Add(1)
			case "/attestations":
				w.WriteHeader(http.StatusForbidden)
				return
			}
			handler(w, r)
		})
		time.Sleep(14 * time.Second)
		synctest.Wait()

		select {
		case <-s.done:
			t.Fatal("an attestation refusal stopped the runner")
		default:
		}
		assert.EqualValues(t, 2, acquired.Load(), "asked at 10s and again at 13s")
	})
}

// A wait between cycles ends at the assignment's expiry, so the runner stops
// then rather than asking once more after it.
func TestRunStopsAtExpiryRatherThanAfterItsWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		expiresAt := time.Now().Add(11 * time.Second)
		api := newControlAPI()
		api.assignment = func() Assignment {
			assignment := serverAssignment()
			assignment.ExpiresAt = expiresAt
			return assignment
		}
		handler := api.handler(t)
		var acquired atomic.Int64
		s := startTestRunner(t, func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/assignments":
				acquired.Add(1)
			case "/attestations":
				w.WriteHeader(http.StatusForbidden)
				return
			}
			handler(w, r)
		})
		time.Sleep(time.Until(expiresAt))
		synctest.Wait()

		select {
		case <-s.done:
		default:
			t.Fatal("the runner waited past its assignment's expiry")
		}
		assert.EqualValues(t, 1, acquired.Load())
	})
}
