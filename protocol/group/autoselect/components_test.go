package autoselect

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/getlantern/lantern-box/adapter"
	"github.com/getlantern/lantern-box/protocol/group/autoselect/internal/ledger"
	"github.com/getlantern/lantern-box/protocol/group/internal/grouptest"
)

func TestDecisionEngineRetainsMeasuredSelection(t *testing.T) {
	e := newDecisionEngine(mutableAutoSelectConfig{}, defaultHistoryParams())
	current := rankedCandidate{tag: "current", delayMs: 300, demote: demoteSoft, streak: consecutiveUserFailureLimit}
	pool := []rankedCandidate{{tag: "held", delayMs: 40}, {tag: "unknown"}}
	candidates := append(pool, current)
	choice := e.selectMember("tcp", current.tag, pool, candidates,
		func(tag string) bool { return tag == "held" },
		func(rankedCandidate) string { return "" },
		func(string) bool { return true },
	)
	require.Equal(t, chooseMember, choice.action)
	require.Equal(t, current.tag, choice.candidate.tag)
}

func TestDetectorDistinguishesUnansweredDestinations(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := degradationDetector{book: ledger.NewBook(ledgerRules(defaultUserFailureWindow))}
		owner := ledger.Owner{Tag: "a", Membership: 1}
		m := d.book.Member(owner)
		start := time.Now()
		d.book.RecordFor(m, ledger.Event{Member: owner, Net: ledger.TCP, Outcome: ledger.Answered, Dest: 1, Started: start, At: start}, start)
		time.Sleep(time.Second)
		wait := time.Now()
		time.Sleep(time.Second)
		other := time.Now()
		d.book.RecordFor(m, ledger.Event{Member: owner, Net: ledger.TCP, Outcome: ledger.Answered, Dest: 2, Started: other, At: other}, other)
		time.Sleep(time.Second)
		miss := ledger.Event{Member: owner, Net: ledger.TCP, Outcome: ledger.Failed, Dest: 3, Started: wait, Waiting: wait, At: time.Now()}
		unknown := d.observeFailureLocked(m, miss, adapter.UserFailureNoResponse, false)
		require.True(t, unknown.silent)
		require.False(t, unknown.charge)
		miss.Dest = 1
		known := d.observeFailureLocked(m, miss, adapter.UserFailureNoResponse, false)
		require.False(t, known.silent)
		require.True(t, known.charge)
	})
}

func TestSchedulerKeepsCanceledProbeBusyUntilReturn(t *testing.T) {
	var p probeScheduler
	p.init()
	first, second := &grouptest.Outbound{Name: "first"}, &grouptest.Outbound{Name: "second"}
	ctx, cancel := context.WithCancel(t.Context())
	attempt := &probeAttempt{outbound: first, cancel: cancel, holdsSlot: true, watchdog: time.NewTimer(time.Hour)}
	defer attempt.watchdog.Stop()
	p.inFlightProbes[first] = attempt
	p.probeSlotsUsed = 1
	p.cancelProbeLocked(attempt)
	require.ErrorIs(t, ctx.Err(), context.Canceled)
	require.False(t, p.canStartLocked(second, true, 1))
	p.releaseProbeSlotLocked(attempt)
	require.True(t, p.canStartLocked(second, true, 1))
	require.False(t, p.canStartLocked(first, false, 1))
	p.returnedLocked(attempt)
	require.True(t, p.canStartLocked(first, true, 1))
}
