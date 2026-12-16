package outboundeval

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	A "github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/log"
	O "github.com/sagernet/sing-box/option"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type managedTestOutbound struct {
	stubOutbound
	closes atomic.Int32
	closed chan struct{}
}

func (o *managedTestOutbound) Close() error {
	if o.closes.Add(1) == 1 {
		close(o.closed)
	}
	return nil
}

func assertOutboundsClosed(t *testing.T, outbounds []*managedTestOutbound) {
	t.Helper()
	for _, out := range outbounds {
		assert.EqualValues(t, 1, out.closes.Load(), "outbound %q", out.Tag())
	}
}

type assignmentTestManager struct {
	A.OutboundManager
	mu           sync.Mutex
	outbounds    map[string]A.Outbound
	created      []*managedTestOutbound
	options      []any
	createCalls  int
	failCreateAt int
	createErr    error
	removeErr    error
	onCreate     func(context.Context)
}

func (m *assignmentTestManager) Outbound(tag string) (A.Outbound, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out, found := m.outbounds[tag]
	return out, found
}

func (m *assignmentTestManager) Create(ctx context.Context, _ A.Router, _ log.ContextLogger, tag, _ string, options any) error {
	if m.onCreate != nil {
		m.onCreate(ctx)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.createCalls++
	if m.createCalls == m.failCreateAt {
		return m.createErr
	}
	if _, exists := m.outbounds[tag]; exists {
		return errors.New("replacement of an existing outbound")
	}
	out := &managedTestOutbound{stubOutbound: stubOutbound{tag: tag}, closed: make(chan struct{})}
	m.outbounds[tag] = out
	m.created = append(m.created, out)
	m.options = append(m.options, options)
	return nil
}

func (m *assignmentTestManager) Remove(tag string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	out, exists := m.outbounds[tag]
	if !exists {
		return errors.New("outbound already removed")
	}
	delete(m.outbounds, tag)
	return errors.Join(out.(*managedTestOutbound).Close(), m.removeErr)
}

type managedTestEndpoint struct {
	managedTestOutbound
}

func (*managedTestEndpoint) Start(A.StartStage) error { return nil }

type assignmentTestEndpoints struct {
	A.EndpointManager
	mu        sync.Mutex
	endpoints map[string]*managedTestEndpoint
	created   []*managedTestEndpoint
	options   []any
}

func (m *assignmentTestEndpoints) Create(_ context.Context, _ A.Router, _ log.ContextLogger, tag, _ string, options any) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	endpoint := &managedTestEndpoint{managedTestOutbound{
		stubOutbound: stubOutbound{tag: tag}, closed: make(chan struct{}),
	}}
	m.endpoints[tag] = endpoint
	m.created = append(m.created, endpoint)
	m.options = append(m.options, options)
	return nil
}

func (m *assignmentTestEndpoints) Get(tag string) (A.Endpoint, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	endpoint, found := m.endpoints[tag]
	return endpoint, found
}

func (m *assignmentTestEndpoints) Remove(tag string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	endpoint, exists := m.endpoints[tag]
	if !exists {
		return errors.New("endpoint already removed")
	}
	delete(m.endpoints, tag)
	return endpoint.Close()
}

func targetOptions(target *EvaluationTarget) any {
	switch options := target.Options.(type) {
	case O.Outbound:
		return options.Options
	case O.Endpoint:
		return options.Options
	}
	return nil
}

func assignmentWithOutbounds() Assignment {
	assignment := serverAssignment()
	assignment.Sample.FreshSessionDelayMS = 0
	assignment.Candidate = proxyTarget("candidate")
	assignment.Control = proxyTarget("direct")
	return assignment
}

func serviceWithAssignmentManager(t *testing.T) (*testRunner, *assignmentTestManager) {
	t.Helper()
	s := newTestRunner(t, testOptions())
	manager := &assignmentTestManager{outbounds: map[string]A.Outbound{
		"candidate": testCandidate(), "direct": testControl(),
	}}
	s.outbounds = manager
	s.attest = func(_ context.Context, request AttestationRequest) (Attestation, error) {
		return Attestation{Token: "attested-" + request.Challenge}, nil
	}
	return s, manager
}

func TestAssignmentOutboundsAreCreatedAndRemoved(t *testing.T) {
	s, manager := serviceWithAssignmentManager(t)
	configuredCandidate, _ := manager.Outbound("candidate")
	configuredControl, _ := manager.Outbound("direct")
	assignment := assignmentWithOutbounds()
	measured := &recorder{}
	s.measure = func(_ context.Context, out A.Outbound, _ string) Attempt {
		measured.record(out.Tag())
		return Attempt{Reachable: true}
	}

	report, err := s.measureAssignment(assignment)

	require.NoError(t, err)
	require.NoError(t, s.Close())
	requireCompleteGrid(t, report, assignment.Sample)
	windows := int(assignment.Sample.WindowsPerExit)
	require.Len(t, manager.created, 2*windows, "each window measures through targets of its own")
	assert.Equal(t, slices.Repeat([]any{targetOptions(assignment.Candidate), targetOptions(assignment.Control)}, windows),
		manager.options)
	assertOutboundsClosed(t, manager.created)
	var expected []string
	for _, out := range manager.created {
		_, found := manager.Outbound(out.Tag())
		assert.False(t, found)
		expected = append(expected, slices.Repeat([]string{out.Tag()}, int(assignment.Sample.AttemptsPerWindow))...)
	}
	assert.ElementsMatch(t, expected, measured.recorded())
	currentCandidate, _ := manager.Outbound("candidate")
	currentControl, _ := manager.Outbound("direct")
	assert.Same(t, configuredCandidate, currentCandidate, "a configured outbound is never replaced")
	assert.Same(t, configuredControl, currentControl, "a configured outbound is never replaced")
}

func TestAssignmentTargetsUseTheManagerOfTheirKind(t *testing.T) {
	s, manager := serviceWithAssignmentManager(t)
	endpoints := &assignmentTestEndpoints{endpoints: map[string]*managedTestEndpoint{}}
	s.endpoints = endpoints
	assignment := assignmentWithOutbounds()
	assignment.Control = &EvaluationTarget{Type: EvaluationTargetEndpoint, Options: O.Endpoint{
		Type: "wireguard", Tag: "control", Options: &O.WireGuardEndpointOptions{},
	}}
	measured := &recorder{}
	s.measure = func(_ context.Context, out A.Outbound, _ string) Attempt {
		measured.record(out.Tag())
		return Attempt{Reachable: true}
	}

	report, err := s.measureAssignment(assignment)

	require.NoError(t, err)
	requireCompleteGrid(t, report, assignment.Sample)
	windows := int(assignment.Sample.WindowsPerExit)
	require.Len(t, manager.created, windows)
	require.Len(t, endpoints.created, windows)
	assert.Equal(t, slices.Repeat([]any{targetOptions(assignment.Candidate)}, windows), manager.options)
	assert.Equal(t, slices.Repeat([]any{targetOptions(assignment.Control)}, windows), endpoints.options)
	var expected []string
	for i := range windows {
		attempts := int(assignment.Sample.AttemptsPerWindow)
		expected = append(expected, slices.Repeat([]string{manager.created[i].Tag()}, attempts)...)
		expected = append(expected, slices.Repeat([]string{endpoints.created[i].Tag()}, attempts)...)
		assert.EqualValues(t, 1, endpoints.created[i].closes.Load())
	}
	assert.ElementsMatch(t, expected, measured.recorded())
	assertOutboundsClosed(t, manager.created)
	assert.Empty(t, endpoints.endpoints)
	assert.Len(t, manager.outbounds, 2)
}

func TestAssignmentOutboundsCleanUpCreationFailure(t *testing.T) {
	for _, failAt := range []int{1, 2} {
		t.Run(strconv.Itoa(failAt), func(t *testing.T) {
			s, manager := serviceWithAssignmentManager(t)
			manager.failCreateAt = failAt
			manager.createErr = errors.New("create failed")
			s.measure = func(context.Context, A.Outbound, string) Attempt {
				t.Fatal("measurement after creation failed")
				return Attempt{}
			}

			_, err := s.measureAssignment(assignmentWithOutbounds())

			require.ErrorIs(t, err, manager.createErr)
			require.Len(t, manager.created, failAt-1)
			assertOutboundsClosed(t, manager.created)
			assert.Len(t, manager.outbounds, 2)
		})
	}
}

func TestAssignmentOutboundsKeepAMeasuredGridPastACleanupError(t *testing.T) {
	s, manager := serviceWithAssignmentManager(t)
	manager.removeErr = errors.New("close failed")
	s.measure = reachableMeasure

	report, err := s.measureAssignment(assignmentWithOutbounds())

	require.NoError(t, err)
	requireCompleteGrid(t, report, assignmentWithOutbounds().Sample)
	require.Len(t, manager.created, 2*int(assignmentWithOutbounds().Sample.WindowsPerExit))
	assertOutboundsClosed(t, manager.created)
}

func TestAssignmentOutboundsSurfaceCleanupErrorsOfAFailedMeasurement(t *testing.T) {
	s, manager := serviceWithAssignmentManager(t)
	manager.removeErr = errors.New("close failed")
	manager.failCreateAt = 2
	manager.createErr = errors.New("create failed")

	_, err := s.measureAssignment(assignmentWithOutbounds())

	require.ErrorIs(t, err, manager.createErr)
	assert.ErrorIs(t, err, manager.removeErr)
}

func TestAssignmentPadsAWindowWhoseTargetsOutlastItsBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, manager := serviceWithAssignmentManager(t)
		assignment := assignmentWithOutbounds()
		var creates atomic.Int64
		manager.onCreate = func(context.Context) {
			// The second window's candidate takes the whole window to start.
			if creates.Add(1) == 3 {
				time.Sleep(assignment.Sample.windowDuration() + time.Millisecond)
			}
		}
		s.measure = reachableMeasure

		report, err := s.measureAssignment(assignment)

		require.NoError(t, err, "the windows already measured are kept")
		requireCompleteGrid(t, report, assignment.Sample)
		for _, attempt := range report.Windows[1].CandidateAttempts {
			assert.Equal(t, failureWindowDeadline, attempt.FailureCode)
		}
		assert.True(t, report.Windows[0].CandidateAttempts[0].Reachable)
	})
}

func TestAssignmentOutboundsAreNotCreatedForAnUnattestedWindow(t *testing.T) {
	s, manager := serviceWithAssignmentManager(t)
	s.attest = func(context.Context, AttestationRequest) (Attestation, error) {
		return Attestation{}, apiError{status: http.StatusForbidden}
	}
	s.measure = func(context.Context, A.Outbound, string) Attempt {
		t.Fatal("measurement after attestation failed")
		return Attempt{}
	}

	_, err := s.measureAssignment(assignmentWithOutbounds())

	require.ErrorIs(t, err, errUnattestedWindow)
	assert.Empty(t, manager.created)
	assert.Len(t, manager.outbounds, 2)
}

func TestCloseRemovesAssignmentOutboundsDuringMeasurement(t *testing.T) {
	s, manager := serviceWithAssignmentManager(t)
	measuring := make(chan struct{})
	var once sync.Once
	s.measure = func(_ context.Context, out A.Outbound, _ string) Attempt {
		once.Do(func() { close(measuring) })
		<-out.(*managedTestOutbound).closed
		return Attempt{FailureCode: failureCanceled}
	}
	done := make(chan error, 1)
	go func() {
		_, err := s.measureAssignment(assignmentWithOutbounds())
		done <- err
	}()
	select {
	case <-measuring:
	case <-time.After(time.Second):
		t.Fatal("measurement did not start")
	}

	require.NoError(t, s.Close())
	require.NoError(t, s.Close())

	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(time.Second):
		t.Fatal("measurement did not stop")
	}
	require.Len(t, manager.created, 2)
	assertOutboundsClosed(t, manager.created)
	assert.Len(t, manager.outbounds, 2)
}

func TestCloseDuringAssignmentOutboundCreation(t *testing.T) {
	s, manager := serviceWithAssignmentManager(t)
	creating := make(chan struct{})
	manager.onCreate = func(ctx context.Context) {
		close(creating)
		<-ctx.Done()
	}
	done := make(chan error, 1)
	go func() {
		_, err := s.measureAssignment(assignmentWithOutbounds())
		done <- err
	}()
	select {
	case <-creating:
	case <-time.After(time.Second):
		t.Fatal("creation did not start")
	}

	require.NoError(t, s.Close())

	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(time.Second):
		t.Fatal("creation did not stop")
	}
	require.Len(t, manager.created, 1)
	assertOutboundsClosed(t, manager.created)
	assert.Len(t, manager.outbounds, 2)
}

// Not in a synctest bubble: a goroutine waiting on a mutex does not let its
// clock advance.
func TestCloseDoesNotOutwaitItsGracePeriodForAStalledCreation(t *testing.T) {
	s, manager := liveService(t, "", newControlAPI().handler(t))
	creating, release := make(chan struct{}), make(chan struct{})
	defer close(release)
	manager.onCreate = func(context.Context) {
		close(creating)
		<-release
	}
	require.NoError(t, s.Start(A.StartStateStarted))
	require.NoError(t, s.Update(testGrant("a")))
	<-creating
	start := time.Now()

	require.NoError(t, s.Close())

	assert.Less(t, time.Since(start), closeGracePeriod+time.Second)
}

func TestAssignmentDeadlineStopsOutboundCreation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, manager := serviceWithAssignmentManager(t)
		s.timeService = fixedTime{at: fixedNow}
		assignment := assignmentWithOutbounds()
		assignment.ExpiresAt = fixedNow.Add(time.Second)
		manager.onCreate = func(ctx context.Context) {
			<-ctx.Done()
		}
		start := time.Now()

		_, err := s.measureAssignment(assignment)

		require.ErrorIs(t, err, context.DeadlineExceeded)
		assert.Equal(t, time.Second, time.Since(start))
		assert.NoError(t, s.ctx.Err())
		require.Len(t, manager.created, 1)
		assertOutboundsClosed(t, manager.created)
		assert.Len(t, manager.outbounds, 2)
	})
}
