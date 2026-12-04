package ledger

import (
	"math/rand/v2"
	"runtime"
	"slices"
	"testing"
	"time"
	"weak"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var (
	t0    = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	sel   = Owner{Tag: "a", Membership: 1}
	other = []Owner{{Tag: "b", Membership: 2}, {Tag: "c", Membership: 3}}
	// The horizon is Lateness + Window = 24s, well inside the 120s the
	// generated outcomes span, so folding is exercised. An outcome's attempt
	// begins at most 7s before it is seen, so no answer reaches past it.
	rules = Rules{Limit: 2, Window: 20 * time.Second, UDPRetryWindow: 5 * time.Second, Fresh: 8 * time.Second,
		Lateness: 4 * time.Second, HoldOff: 10 * time.Second}
	owners = append([]Owner{sel}, other...)
)

func at(d time.Duration) time.Time { return t0.Add(d) }

func (o *eventOracle) inheritBounded(s schedEvent) {
	if s.net == UDP {
		o.switches = append(o.switches, s)
		if len(o.switches) > maxInheritances {
			o.switches = o.switches[1:]
		}
	}
}

func (o *eventOracle) recordBounded(e Event) {
	o.outcomes = append(o.outcomes, e)
	if e.Outcome != Answered || e.Dest == 0 || len(o.outcomes) <= maxDestinations {
		return
	}
	last := make(map[uint64]time.Time)
	for _, a := range o.answers(e.Member, e.Net) {
		if prev, seen := last[a.Dest]; a.Dest != 0 && (!seen || a.At.After(prev)) {
			last[a.Dest] = a.At
		}
	}
	if len(last) <= maxDestinations {
		return
	}
	oldest := e.Dest
	for dest, at := range last {
		if at.Before(last[oldest]) || at.Equal(last[oldest]) && dest < oldest {
			oldest = dest
		}
	}
	// Answers to a forgotten destination still count as the member's answers.
	for i, a := range o.outcomes {
		if a.Member == e.Member && a.Net == e.Net && a.Outcome == Answered && a.Dest == oldest {
			o.outcomes[i].Dest = 0
		}
	}
}

func (o *eventOracle) recordTrialBounded(e Event) {
	if e.TrialFor != sel || !o.inEra(e) {
		return
	}
	o.trials = append(o.trials, e)
	if len(o.trials) <= maxTrials {
		return
	}
	oldest, count := len(o.trials)-1, 0
	for i, t := range o.trials {
		if t.Net == e.Net && (t.Outcome == Answered) == (e.Outcome == Answered) {
			count++
			if eventOrder(t, o.trials[oldest]) < 0 {
				oldest = i
			}
		}
	}
	if count > maxTrials {
		o.trials = slices.Delete(o.trials, oldest, oldest+1)
	}
}

// applyBoth makes o on the book at its delivery time, and, if the book took
// it, on the oracle, with the folding suite's retention caps and time floors.
func applyBoth(b *Book, or *eventOracle, o schedEvent) {
	now := o.deliver
	floor := func(t time.Time) time.Time {
		if b.now.IsZero() {
			return t
		}
		return maxTime(t, b.now.Add(-rules.horizon()))
	}
	switch o.kind {
	case evOutcome:
		late := b.late
		b.Record(o.e, now)
		if b.late == late {
			or.recordBounded(o.e)
		}
	case evTrial:
		late := b.late
		b.RecordTrial(o.e, now)
		if b.late == late {
			or.recordTrialBounded(o.e)
		}
	case evAbsolve:
		b.Absolve(o.owner, o.net, o.t, now)
		o.t = floor(o.t)
		or.absolutions = append(or.absolutions, o)
	case evEra:
		at := floor(o.t)
		b.NewEra(o.t)
		or.eraStart = maxTime(or.eraStart, at)
	case evOutage:
		end := o.t
		switch {
		case b.outageOpen && !o.open:
			end = maxTime(end, b.now)
		case !o.open && end.After(b.outageEnd):
			end = floor(end)
		}
		b.SetOutage(o.open, o.t)
		or.outageOpen, or.outageEnd = o.open, maxTime(or.outageEnd, end)
	case evSwitch:
		b.Switch(o.net, o.owner, sel, now, false)
		o.t = now
		or.inheritBounded(o)
	}
}

// randomEvent returns an outcome seen within span, every one of its times on
// a whole second so that ties are common.
func randomEvent(r *rand.Rand, n Net, member Owner, span int) Event {
	started := at(time.Duration(r.IntN(span)) * time.Second)
	waiting := started
	if r.IntN(2) == 0 {
		waiting = started.Add(time.Duration(r.IntN(3)) * time.Second)
	}
	e := Event{
		Member:  member,
		Net:     n,
		Outcome: Outcome(r.IntN(3)),
		Started: started,
		Waiting: waiting,
		At:      waiting.Add(time.Duration(1+r.IntN(5)) * time.Second),
		Dest:    uint64(r.IntN(3)),
		Conn:    uint64(r.IntN(3)),
	}
	// Taken from Conn, which no TCP verdict reads, so a seed's events stay
	// as they were.
	e.Silent = n == TCP && e.Outcome == Failed && e.Conn == 1
	return e
}

// randomSchedule returns up to n ops on one network, each delivered within
// Lateness of what it reports, in delivery order; ties in delivery are
// shuffled.
func randomSchedule(r *rand.Rand, n, span int) []schedEvent {
	nt := Net(r.IntN(2))
	ops := make([]schedEvent, 1+r.IntN(n))
	for i := range ops {
		var o schedEvent
		switch k := r.IntN(20); {
		case k < 9:
			o = schedEvent{kind: evOutcome, e: randomEvent(r, nt, sel, span)}
		case k < 12:
			o = schedEvent{kind: evOutcome, e: randomEvent(r, nt, other[r.IntN(len(other))], span)}
		case k < 15:
			e := randomEvent(r, nt, other[r.IntN(len(other))], span)
			e.TrialFor = sel
			o = schedEvent{kind: evTrial, e: e}
		case k < 16:
			o = schedEvent{kind: evAbsolve, owner: sel, net: nt, t: at(time.Duration(r.IntN(span)) * time.Second)}
		case k < 17:
			o = schedEvent{kind: evEra, t: at(time.Duration(r.IntN(span)) * time.Second)}
		case k < 19:
			o = schedEvent{kind: evOutage, open: r.IntN(2) == 0, t: at(time.Duration(r.IntN(span)) * time.Second)}
		default:
			o = schedEvent{kind: evSwitch, owner: other[r.IntN(len(other))], net: nt, t: at(time.Duration(r.IntN(span)) * time.Second)}
		}
		switch o.kind {
		case evOutcome, evTrial:
			o.deliver = o.e.At.Add(time.Duration(r.IntN(int(rules.Lateness/time.Second)+1)) * time.Second)
		case evEra, evOutage:
			// The bound is the call time, an older time, or none.
			o.deliver = o.t
			switch r.IntN(3) {
			case 1:
				o.t = o.t.Add(-time.Duration(r.IntN(span)) * time.Second)
			case 2:
				o.t = time.Time{}
			}
		default:
			o.deliver = o.t
		}
		ops[i] = o
	}
	r.Shuffle(len(ops), func(i, j int) { ops[i], ops[j] = ops[j], ops[i] })
	slices.SortStableFunc(ops, func(a, b schedEvent) int { return a.deliver.Compare(b.deliver) })
	return ops
}

type verdicts struct {
	Streaks [3][2][]Streak
	Trials  [2][]Trial
	Answers [3][2][2]time.Time
}

type judge interface {
	streak(Owner, Net, time.Time) Streak
	trial(Net, time.Time) Trial
	lastAnswer(Owner, Net) (time.Time, time.Time)
}

// bookJudge is a Book judging by owner.
type bookJudge struct{ *Book }

func (j bookJudge) streak(m Owner, n Net, now time.Time) Streak {
	return j.StreakOf(j.Member(m), n, now)
}

func (j bookJudge) lastAnswer(m Owner, n Net) (time.Time, time.Time) { return j.LastAnswer(m, n) }

func (j bookJudge) trial(n Net, now time.Time) Trial {
	return j.TrialOf(j.Member(sel), sel.Tag, n, time.Time{}, now)
}

var askAfter = []time.Duration{0, 3 * time.Second, 10 * time.Second, 25 * time.Second}

func verdictsOf(j judge, now time.Time) verdicts {
	var v verdicts
	for mi, m := range owners {
		for n := range Net(2) {
			for _, d := range askAfter {
				v.Streaks[mi][n] = append(v.Streaks[mi][n], j.streak(m, n, now.Add(d)))
			}
			a, s := j.lastAnswer(m, n)
			v.Answers[mi][n] = [2]time.Time{a, s}
		}
	}
	for n := range Net(2) {
		for _, d := range askAfter {
			v.Trials[n] = append(v.Trials[n], j.trial(n, now.Add(d)))
		}
	}
	return v
}

// The Book, folding what it no longer keeps apart, gives the verdicts of the
// oracle, which keeps everything, after every delivery: for every arrival
// order whose lateness is within Lateness, and with ties common.
func TestBookMatchesOracle(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 1))
	for range 3000 {
		ops := randomSchedule(r, 40, 120)
		b, or := NewBook(rules), &eventOracle{r: rules}
		for i, o := range ops {
			applyBoth(b, or, o)
			if !assert.Equal(t, verdictsOf(or, o.deliver), verdictsOf(bookJudge{b}, o.deliver), "after %v", ops[:i+1]) {
				t.FailNow()
			}
		}
	}
}

// FuzzBookMatchesOracle is TestBookMatchesOracle on fuzzed schedules.
func FuzzBookMatchesOracle(f *testing.F) {
	f.Add(uint64(1), uint64(2))
	f.Add(uint64(7), uint64(11))
	f.Fuzz(func(t *testing.T, s1, s2 uint64) {
		ops := randomSchedule(rand.New(rand.NewPCG(s1, s2)), 60, 200)
		b, or := NewBook(rules), &eventOracle{r: rules}
		for i, o := range ops {
			applyBoth(b, or, o)
			require.Equal(t, verdictsOf(or, o.deliver), verdictsOf(bookJudge{b}, o.deliver), "after %v", ops[:i+1])
		}
	})
}

// permutations calls f with every order of ops, by Heap's algorithm.
func permutations(ops []schedEvent, f func([]schedEvent)) {
	p := slices.Clone(ops)
	c := make([]int, len(p))
	f(p)
	for i := 0; i < len(p); {
		if c[i] < i {
			if i%2 == 0 {
				p[0], p[i] = p[i], p[0]
			} else {
				p[c[i]], p[i] = p[i], p[c[i]]
			}
			f(p)
			c[i]++
			i = 0
		} else {
			c[i] = 0
			i++
		}
	}
}

// Every order of reporting the same outcomes, each within Lateness, gives
// the same verdicts, ties included.
func TestVerdictsIgnoreReportingOrder(t *testing.T) {
	r := rand.New(rand.NewPCG(2, 2))
	for range 500 {
		var ops []schedEvent
		for range 1 + r.IntN(6) {
			o := schedEvent{kind: evOutcome, e: randomEvent(r, Net(r.IntN(2)), owners[r.IntN(2)], 6)}
			if r.IntN(4) == 0 {
				o.kind, o.e.TrialFor = evTrial, sel
				o.e.Member = other[r.IntN(len(other))]
				o.e.Net = TCP
			}
			ops = append(ops, o)
		}
		var now time.Time
		for _, o := range ops {
			now = maxTime(now, o.e.At)
		}
		book := func(p []schedEvent) *Book {
			b := NewBook(rules)
			for _, o := range p {
				if o.kind == evTrial {
					b.RecordTrial(o.e, now)
				} else {
					b.Record(o.e, now)
				}
			}
			return b
		}
		want := verdictsOf(bookJudge{book(ops)}, now)
		permutations(ops, func(p []schedEvent) {
			if got := verdictsOf(bookJudge{book(p)}, now); !assert.Equal(t, want, got, "ops %v", p) {
				t.FailNow()
			}
		})
	}
}

func TestReportLaterThanLatenessIsDropped(t *testing.T) {
	b := NewBook(rules)
	e := Event{Member: sel, Net: TCP, Outcome: Failed, Started: at(0), At: at(time.Second)}
	b.Record(e, e.At.Add(rules.Lateness+time.Nanosecond))
	assert.Equal(t, uint64(1), b.late)
	e.Started, e.At = at(2*time.Second), at(3*time.Second)
	b.Record(e, e.At.Add(rules.Lateness))
	assert.Equal(t, 1, b.StreakOf(b.Member(sel), TCP, at(4*time.Second)).Count, "only the report within Lateness counts")
}

// A member failing without answering for longer than the horizon keeps its
// run: what is folded is the same run.
func TestFoldingKeepsTheRun(t *testing.T) {
	b := NewBook(rules)
	for i := range 30 {
		started := at(time.Duration(i) * 3 * time.Second)
		b.Record(Event{Member: sel, Net: TCP, Outcome: Failed, Started: started, At: started.Add(time.Second)}, started.Add(time.Second))
	}
	st := b.StreakOf(b.Member(sel), TCP, at(90*time.Second))
	assert.Equal(t, 30, st.Count)
	assert.Equal(t, at(time.Second), st.FirstAt)
	assert.Equal(t, at(4*time.Second), st.LimitAt)
	assert.True(t, st.FailedSinceAnswer)
	b.Record(Event{Member: sel, Net: TCP, Outcome: Answered, Started: at(89 * time.Second), At: at(90 * time.Second)}, at(90*time.Second))
	assert.Zero(t, b.StreakOf(b.Member(sel), TCP, at(90*time.Second)), "an answer voids what was folded whole")
}

func TestUncountedMissesDoNotPushOutCountedOnes(t *testing.T) {
	b := NewBook(rules)
	rec := func(e Event) { b.Record(e, e.At) }
	rec(Event{Member: sel, Net: UDP, Outcome: Answered, Started: at(0), At: at(0), Dest: 1})
	rec(Event{Member: sel, Net: UDP, Outcome: Unanswered, Started: at(time.Second), At: at(2500 * time.Millisecond), Dest: 1})
	// As a peer-to-peer socket's sends to peers that never answer do.
	for i := range maxEvents + 1 {
		started := at(time.Second + time.Duration(i+1)*time.Millisecond)
		rec(Event{Member: sel, Net: UDP, Outcome: Unanswered, Started: started, At: started.Add(1500 * time.Millisecond), Dest: 2})
	}
	rec(Event{Member: sel, Net: UDP, Outcome: Unanswered, Started: at(3 * time.Second), At: at(4500 * time.Millisecond), Dest: 1})
	assert.Equal(t, 2, b.StreakOf(b.Member(sel), UDP, at(5*time.Second)).Count, "misses that count for nothing don't push out the streak's first")
}

func TestOverlappingFailuresDoNotPushOutTheRun(t *testing.T) {
	b := NewBook(rules)
	rec := func(e Event) { b.Record(e, e.At) }
	rec(Event{Member: sel, Net: TCP, Outcome: Failed, Started: at(0), At: at(time.Second)})
	rec(Event{Member: sel, Net: TCP, Outcome: Failed, Started: at(2 * time.Second), At: at(3 * time.Second)})
	// Parallel conns opened before the second failure, failing after it,
	// are part of the same event.
	for i := range maxEvents + 8 {
		rec(Event{Member: sel, Net: TCP, Outcome: Failed, Started: at(2500 * time.Millisecond),
			At: at(4*time.Second + time.Duration(i)*time.Millisecond)})
	}
	st := b.StreakOf(b.Member(sel), TCP, at(5*time.Second))
	assert.Equal(t, 2, st.Count)
	assert.Equal(t, at(3*time.Second), st.LimitAt, "the run keeps the failures that reached the limit")
}

func TestLateReplyDoesNotEvictANewerDestination(t *testing.T) {
	b := NewBook(rules)
	for i := range maxDestinations {
		e := Event{Member: sel, Net: UDP, Outcome: Answered, Started: at(10 * time.Second), At: at(10*time.Second + time.Duration(i)*time.Millisecond), Dest: uint64(i + 1)}
		b.Record(e, at(11*time.Second))
	}
	b.Record(Event{Member: sel, Net: UDP, Outcome: Answered, Started: at(8 * time.Second), At: at(8 * time.Second), Dest: 1000}, at(11*time.Second))
	assert.True(t, b.Known(sel, UDP, 1, at(time.Minute)), "the destination answered longest ago is still newer than the late reply")
	assert.False(t, b.Known(sel, UDP, 1000, at(time.Minute)))
}

func TestExpiredMoveDoesNotHideNewerEvidence(t *testing.T) {
	b := NewBook(rules)
	rec := func(e Event) { b.Record(e, e.At) }
	rec(Event{Member: sel, Net: TCP, Outcome: Unanswered, Started: at(0), At: at(time.Second)})
	rec(Event{Member: sel, Net: TCP, Outcome: Unanswered, Started: at(time.Second), At: at(2 * time.Second)})
	b.RecordTrial(Event{Member: other[0], Net: TCP, Outcome: Answered, Started: at(2 * time.Second), At: at(3 * time.Second), TrialFor: sel}, at(3*time.Second))
	later := at(3*time.Second + 2*rules.Fresh)
	rec(Event{Member: sel, Net: TCP, Outcome: Unanswered, Started: later, At: later.Add(time.Second)})
	rec(Event{Member: sel, Net: TCP, Outcome: Unanswered, Started: later.Add(time.Second), At: later.Add(2 * time.Second)})
	b.RecordTrial(Event{Member: other[1], Net: TCP, Outcome: Answered, Started: later.Add(2 * time.Second), At: later.Add(3 * time.Second), TrialFor: sel}, later.Add(3*time.Second))
	assert.Equal(t, other[1].Tag, b.TrialOf(b.Member(sel), sel.Tag, TCP, time.Time{}, later.Add(3*time.Second)).Move, "a move long over doesn't stop the replay")
}

// Misses on one TCP destination that never answered through a member never
// reach the limit while the member answered another within Window.
func TestOneDeadHostNeverReleases(t *testing.T) {
	r := rand.New(rand.NewPCG(5, 5))
	for range 2000 {
		b := NewBook(rules)
		answered := at(time.Duration(r.IntN(10)) * time.Second)
		b.Record(Event{Member: sel, Net: TCP, Outcome: Answered, Started: answered.Add(-time.Second), At: answered, Dest: 1}, answered)
		var events []Event
		for range 1 + r.IntN(8) {
			started := answered.Add(time.Duration(r.IntN(int(rules.Window/time.Second)-6)) * time.Second)
			events = append(events, Event{Member: sel, Net: TCP, Outcome: Unanswered, Started: started,
				At: started.Add(time.Duration(1+r.IntN(5)) * time.Second), Dest: 2})
		}
		slices.SortFunc(events, compareEvents)
		for _, e := range events {
			b.Record(e, e.At)
		}
		now := events[len(events)-1].At
		for _, d := range askAfter {
			require.Less(t, b.StreakOf(b.Member(sel), TCP, now.Add(d)).Count, rules.Limit, "answered %v misses %v", answered.Sub(t0), events)
		}
	}
}

func TestDepartureEndsOnlyOnAnswer(t *testing.T) {
	b := NewBook(rules)
	m := b.Member(sel)
	assert.False(t, b.Departed(m, UDP))
	b.Switch(UDP, sel, other[0], at(10*time.Second), true)
	assert.True(t, b.Departed(m, UDP))
	assert.False(t, b.Departed(m, TCP), "a departure is per network")
	b.Record(Event{Member: sel, Net: UDP, Outcome: Answered, Started: at(9 * time.Second), At: at(10 * time.Second)}, at(10*time.Second))
	assert.True(t, b.Departed(m, UDP), "an answer no later than the departure doesn't end it")
	b.Record(Event{Member: sel, Net: UDP, Outcome: Answered, Started: at(11 * time.Second), At: at(12 * time.Second)}, at(12*time.Second))
	assert.False(t, b.Departed(m, UDP), "an answer since ends it")
	b.Switch(UDP, sel, other[0], at(20*time.Second), true)
	b.NewEra(at(21 * time.Second))
	assert.True(t, b.Departed(m, UDP), "a new era doesn't end it")
	b.Switch(UDP, other[1], sel, at(22*time.Second), false)
	assert.False(t, b.Departed(b.Member(other[1]), UDP), "a switch that isn't a release departs nothing")
	another := b.Member(Owner{Tag: sel.Tag, Membership: sel.Membership + 1})
	b.Switch(UDP, sel, other[0], at(30*time.Second), true)
	assert.False(t, b.Departed(another, UDP), "another membership of the tag hasn't departed")
}

// A reply through the member a selection took over from, seen before the
// switch but reported after the new selection's miss to its destination,
// makes that miss count, as it would have had it been reported first.
func TestLateReplyThroughThePredecessorMakesTheMissCount(t *testing.T) {
	prev := other[0]
	miss := Event{Member: sel, Net: UDP, Outcome: Unanswered, Started: at(12 * time.Second), At: at(14 * time.Second), Dest: 7}
	reply := Event{Member: prev, Net: UDP, Outcome: Answered, Started: at(9 * time.Second), At: at(10 * time.Second), Dest: 7}
	for _, replyFirst := range []bool{true, false} {
		b := NewBook(rules)
		if replyFirst {
			b.Record(reply, at(10*time.Second))
		}
		b.Switch(UDP, prev, sel, at(11*time.Second), true)
		b.Record(miss, at(14*time.Second))
		// Verdicts asked for between the reports.
		b.StreakOf(b.Member(sel), UDP, at(14*time.Second))
		b.TrialOf(b.Member(sel), sel.Tag, UDP, at(11*time.Second), at(14*time.Second))
		if !replyFirst {
			b.Record(reply, at(14*time.Second))
		}
		assert.Equal(t, 1, b.StreakOf(b.Member(sel), UDP, at(14*time.Second)).Count, "reply first=%v", replyFirst)
		assert.True(t, b.TrialOf(b.Member(sel), sel.Tag, UDP, at(11*time.Second), at(14*time.Second)).Fresh, "reply first=%v", replyFirst)
	}
}

// An inherited destination the predecessor forgets stops counting for its
// heir, though the heir's streak was asked for while it counted.
func TestForgottenInheritedDestinationStopsCounting(t *testing.T) {
	b := NewBook(rules)
	prev := other[0]
	for i := range maxDestinations {
		d := time.Duration(i+1) * 100 * time.Millisecond
		b.Record(Event{Member: prev, Net: UDP, Outcome: Answered, Started: at(d), At: at(d), Dest: uint64(i + 1)}, at(d))
	}
	b.Switch(UDP, prev, sel, at(10*time.Second), true)
	b.Record(Event{Member: sel, Net: UDP, Outcome: Unanswered, Started: at(11 * time.Second), At: at(13 * time.Second), Dest: 1}, at(13*time.Second))
	b.Record(Event{Member: sel, Net: UDP, Outcome: Unanswered, Started: at(14 * time.Second), At: at(16 * time.Second), Dest: 1}, at(16*time.Second))
	require.Equal(t, 2, b.StreakOf(b.Member(sel), UDP, at(16*time.Second)).Count)
	// A new destination answering through prev forgets the one answered
	// longest ago, 1.
	b.Record(Event{Member: prev, Net: UDP, Outcome: Answered, Started: at(17 * time.Second), At: at(17 * time.Second), Dest: 1000}, at(17*time.Second))
	assert.Zero(t, b.StreakOf(b.Member(sel), UDP, at(17*time.Second)).Count)
}

// A TCP conn opened before a run, whose first response comes once the run
// is folded, voids it whole: the one place the Book is more lenient than the
// spec.
func TestAnswerReachingPastTheHorizonVoidsWhatWasFolded(t *testing.T) {
	b := NewBook(rules)
	rec := func(e Event) { e.Member, e.Net = sel, TCP; b.Record(e, e.At) }
	rec(Event{Outcome: Failed, Started: at(time.Second), At: at(2 * time.Second)})
	rec(Event{Outcome: Failed, Started: at(3 * time.Second), At: at(4 * time.Second)})
	answered := at(4*time.Second + rules.horizon() + time.Second)
	rec(Event{Outcome: Answered, Started: at(0), At: answered})
	assert.Zero(t, b.StreakOf(b.Member(sel), TCP, answered))
}

// A TCP conn opened before a run, whose first response comes while the run
// is kept apart, leaves it: it shows only an established conn working.
func TestSlowAnswerKeepsARecentRun(t *testing.T) {
	b := NewBook(rules)
	rec := func(e Event) { e.Member, e.Net = sel, TCP; b.Record(e, e.At) }
	rec(Event{Outcome: Failed, Started: at(10 * time.Second), At: at(11 * time.Second)})
	rec(Event{Outcome: Failed, Started: at(12 * time.Second), At: at(13 * time.Second)})
	// Its first response comes 25s after it opened, well after the run.
	rec(Event{Outcome: Answered, Started: at(0), At: at(25 * time.Second)})
	assert.Equal(t, 2, b.StreakOf(b.Member(sel), TCP, at(25*time.Second)).Count)
}

// An outage closed with no end ends after every report made during it, as
// the oracle has it with that end.
func TestOutageClosedWithoutAnEndVoidsWhatWasFolded(t *testing.T) {
	b, or := NewBook(rules), &eventOracle{r: rules}
	b.SetOutage(true, time.Time{})
	or.outageOpen = true
	for _, d := range []time.Duration{2, 4, 20} {
		e := Event{Member: sel, Net: TCP, Outcome: Failed, Started: at((d - 1) * time.Second), At: at(d * time.Second)}
		b.Record(e, e.At)
		or.recordBounded(e)
	}
	b.SetOutage(false, time.Time{})
	or.outageOpen, or.outageEnd = false, at(20*time.Second)
	assert.Equal(t, or.streak(sel, TCP, at(21*time.Second)), b.StreakOf(b.Member(sel), TCP, at(21*time.Second)))
}

// A burst past maxEvents within Lateness folds nothing early, so an older
// reply reported after it voids what it voids, as reported before it.
func TestBurstThenOlderReplyIgnoresReportOrder(t *testing.T) {
	events := []Event{
		{Member: sel, Net: UDP, Outcome: Failed, Started: at(10 * time.Second), At: at(11 * time.Second)},
		{Member: sel, Net: UDP, Outcome: Failed, Started: at(12 * time.Second), At: at(13 * time.Second)},
	}
	for i := range maxEvents + 8 {
		events = append(events, Event{Member: sel, Net: UDP, Outcome: Failed, Started: at(12500 * time.Millisecond),
			At: at(13*time.Second + time.Duration(i)*time.Millisecond)})
	}
	reply := Event{Member: sel, Net: UDP, Outcome: Answered, Started: at(12 * time.Second), At: at(12 * time.Second)}
	now := at(14 * time.Second)
	first, last := NewBook(rules), NewBook(rules)
	first.Record(reply, now)
	for _, e := range events {
		first.Record(e, now)
		last.Record(e, now)
	}
	last.Record(reply, now)
	assert.Equal(t, first.StreakOf(first.Member(sel), UDP, now), last.StreakOf(last.Member(sel), UDP, now))
}

// A fresh trial answer stays when trial failures have filled the bound,
// and the failures stay however many answers come.
func TestTrialAnswersAndFailuresAreBoundedApart(t *testing.T) {
	b := NewBook(rules)
	for i := range maxTrials + 4 {
		at := at(time.Duration(i) * time.Millisecond)
		b.RecordTrial(Event{Member: other[0], Net: TCP, Outcome: Failed, Started: at, At: at, TrialFor: sel}, at)
	}
	tiedAt := at(4 * time.Millisecond)
	tied := Event{Member: other[0], Net: TCP, Outcome: Unanswered, Started: tiedAt, At: tiedAt, TrialFor: sel}
	b.RecordTrial(tied, at(time.Duration(maxTrials+4)*time.Millisecond))
	for i := range maxTrials + 4 {
		at := at(time.Duration(maxTrials+4+i) * time.Second)
		b.RecordTrial(Event{Member: other[1], Net: TCP, Outcome: Answered, Started: at, At: at, TrialFor: sel}, at)
	}
	trials := b.log(sel, TCP).trials
	require.Len(t, trials, 2*maxTrials)
	assert.Equal(t, tied, trials[0], "an out-of-order event keeps its canonical place when evicting a tie")
	assert.Equal(t, at(time.Duration(maxTrials+8)*time.Second), trials[maxTrials].At, "the oldest answers were evicted")
	var answers, failed int
	for _, e := range trials {
		if e.Outcome == Answered {
			answers++
		} else {
			failed++
		}
	}
	assert.Equal(t, maxTrials, answers)
	assert.Equal(t, maxTrials, failed, "answers don't push out the failures that set the backoff")
}

// Misses to a UDP destination that never answered don't push a counted miss
// out of the trial evidence.
func TestUncountedUDPMissesKeepTheTrialMiss(t *testing.T) {
	b := NewBook(rules)
	b.Record(Event{Member: sel, Net: UDP, Outcome: Answered, Started: at(0), At: at(0), Dest: 1}, at(0))
	b.Record(Event{Member: sel, Net: UDP, Outcome: Unanswered, Started: at(time.Second), At: at(2 * time.Second), Dest: 1}, at(2*time.Second))
	for i := range maxMisses + 8 {
		seen := at(2*time.Second + time.Duration(i+1)*20*time.Millisecond)
		b.Record(Event{Member: sel, Net: UDP, Outcome: Unanswered, Started: seen.Add(-time.Second), At: seen, Dest: 2}, seen)
	}
	now := at(2*time.Second + time.Duration(maxMisses+8)*20*time.Millisecond)
	assert.True(t, slices.ContainsFunc(b.log(sel, UDP).misses, func(e Event) bool { return e.Dest == 1 }))
	assert.True(t, b.TrialOf(b.Member(sel), sel.Tag, UDP, time.Time{}, now).Fresh)
}

// Failures to one UDP destination that never answered count as one miss
// toward a trial, as misses to one TCP destination do.
func TestRepeatedUDPFailuresToOneDestinationCountOnce(t *testing.T) {
	b := NewBook(rules)
	rec := func(e Event) { b.Record(e, e.At) }
	b.Record(Event{Member: sel, Net: UDP, Outcome: Answered, Started: at(-time.Second), At: at(0), Dest: 1}, at(0))
	rec(Event{Member: sel, Net: UDP, Outcome: Failed, Started: at(2 * time.Second), At: at(3 * time.Second), Dest: 9})
	rec(Event{Member: sel, Net: UDP, Outcome: Failed, Started: at(4 * time.Second), At: at(5 * time.Second), Dest: 9})
	assert.Equal(t, 1, b.TrialOf(b.Member(sel), sel.Tag, UDP, time.Time{}, at(5*time.Second)).Misses)
}

// A miss an answer already voided, folded, doesn't let an answer that
// voids none of the folded failures clear them.
func TestFoldedVoidedMissDoesNotClearFailures(t *testing.T) {
	b := NewBook(rules)
	rec := func(e Event, now time.Time) { e.Member, e.Net = sel, TCP; b.Record(e, now) }
	s := func(d float64) time.Time { return at(time.Duration(d * float64(time.Second))) }
	rec(Event{Outcome: Failed, Started: s(1), At: s(2)}, s(2))
	rec(Event{Outcome: Failed, Started: s(3), At: s(4)}, s(4))
	rec(Event{Outcome: Answered, Started: s(0), At: s(5)}, s(5))
	// Reported after the answer that voids it.
	rec(Event{Outcome: Unanswered, Started: s(4), At: s(4.5)}, s(7))
	rec(Event{Outcome: Failed, Started: s(18), At: s(20)}, s(21))
	// Folds the first three.
	rec(Event{Outcome: Failed, Started: s(27), At: s(28)}, s(29))
	// A reply on a conn opened before them all disproves none of them.
	rec(Event{Outcome: Answered, Started: s(0), At: s(29.5)}, s(29.5))
	assert.Equal(t, 4, b.StreakOf(b.Member(sel), TCP, s(29.5)).Count)
}

// The trial rules on their own, apart from the oracle, which shares them.

func TestTrialResetsToDistinctDestinationsMakeAnAnswerMove(t *testing.T) {
	b := NewBook(rules)
	rec := func(e Event) { e.Member, e.Net = sel, TCP; b.Record(e, e.At) }
	rec(Event{Outcome: Failed, Started: at(0), At: at(time.Second), Dest: 1})
	assert.False(t, b.TrialOf(b.Member(sel), sel.Tag, TCP, time.Time{}, at(time.Second)).Fresh, "a lone reset may be its destination's")
	rec(Event{Outcome: Failed, Started: at(2 * time.Second), At: at(3 * time.Second), Dest: 2})
	assert.True(t, b.TrialOf(b.Member(sel), sel.Tag, TCP, time.Time{}, at(3*time.Second)).Fresh)
	b.RecordTrial(Event{Member: other[0], Net: TCP, Outcome: Answered, Started: at(4 * time.Second), At: at(4 * time.Second), TrialFor: sel}, at(4*time.Second))
	assert.Equal(t, other[0].Tag, b.TrialOf(b.Member(sel), sel.Tag, TCP, time.Time{}, at(4*time.Second)).Move)
}

func TestTrialAfterAFailedTrialAnAnswerWaitsForAMiss(t *testing.T) {
	b := NewBook(rules)
	rec := func(e Event) { e.Member, e.Net = sel, TCP; b.Record(e, e.At) }
	rec(Event{Outcome: Unanswered, Started: at(0), At: at(time.Second)})
	rec(Event{Outcome: Unanswered, Started: at(time.Second), At: at(2 * time.Second)})
	b.RecordTrial(Event{Member: other[0], Net: TCP, Outcome: Failed, Started: at(2 * time.Second), At: at(3 * time.Second), TrialFor: sel}, at(3*time.Second))
	b.RecordTrial(Event{Member: other[1], Net: TCP, Outcome: Answered, Started: at(4 * time.Second), At: at(4 * time.Second), TrialFor: sel}, at(4*time.Second))
	tr := b.TrialOf(b.Member(sel), sel.Tag, TCP, time.Time{}, at(4*time.Second))
	assert.Equal(t, 1, tr.Failures())
	assert.Empty(t, tr.Move)
	assert.Equal(t, other[1].Tag, tr.Pending)
	// A miss on an attempt begun before the answer completes nothing.
	rec(Event{Outcome: Unanswered, Started: at(3 * time.Second), At: at(5 * time.Second)})
	assert.Empty(t, b.TrialOf(b.Member(sel), sel.Tag, TCP, time.Time{}, at(5*time.Second)).Move)
	rec(Event{Outcome: Unanswered, Started: at(5 * time.Second), At: at(6 * time.Second)})
	assert.Equal(t, other[1].Tag, b.TrialOf(b.Member(sel), sel.Tag, TCP, time.Time{}, at(6*time.Second)).Move)
}

func TestTrialAnswerMovesOnTheDestinationGoneSilent(t *testing.T) {
	for _, n := range []Net{TCP, UDP} {
		t.Run(map[Net]string{TCP: "tcp", UDP: "udp"}[n], func(t *testing.T) { testTrialAnswerMovesOnTheDestinationGoneSilent(t, n) })
	}
}

func testTrialAnswerMovesOnTheDestinationGoneSilent(t *testing.T, n Net) {
	const silent, other1, other2 = 1, 2, 3
	setup := func() *Book {
		b := NewBook(rules)
		b.Record(Event{Member: sel, Net: n, Outcome: Answered, Started: at(0), At: at(0), Dest: silent}, at(0))
		b.Record(Event{Member: sel, Net: n, Outcome: Answered, Started: at(0), At: at(0), Dest: other2}, at(0))
		b.Record(Event{Member: sel, Net: n, Outcome: Unanswered, Started: at(time.Second), At: at(2 * time.Second), Dest: silent}, at(2*time.Second))
		return b
	}
	answer := func(b *Book, m Owner, dest uint64, when time.Duration) {
		b.RecordTrial(Event{Member: m, Net: n, Outcome: Answered, Started: at(when), At: at(when), Dest: dest, TrialFor: sel}, at(when))
	}

	b := setup()
	answer(b, other[0], other1, 3*time.Second)
	tr := b.TrialOf(b.Member(sel), sel.Tag, n, time.Time{}, at(3*time.Second))
	assert.Empty(t, tr.Move, "another destination's answer says nothing of the one gone silent")
	assert.Equal(t, other[0].Tag, tr.Pending)
	b.Record(Event{Member: sel, Net: n, Outcome: Unanswered, Started: at(4 * time.Second), At: at(5 * time.Second), Dest: silent}, at(5*time.Second))
	assert.Empty(t, b.TrialOf(b.Member(sel), sel.Tag, n, time.Time{}, at(5*time.Second)).Move, "nor does a further miss on that one")
	b.Record(Event{Member: sel, Net: n, Outcome: Unanswered, Started: at(5 * time.Second), At: at(6 * time.Second), Dest: other2}, at(6*time.Second))
	assert.Equal(t, other[0].Tag, b.TrialOf(b.Member(sel), sel.Tag, n, time.Time{}, at(6*time.Second)).Move, "a miss on a second destination completes the move")

	b = setup()
	answer(b, other[0], silent, 3*time.Second)
	assert.Equal(t, other[0].Tag, b.TrialOf(b.Member(sel), sel.Tag, n, time.Time{}, at(3*time.Second)).Move, "an answer from the silent destination moves at once")

	b = setup()
	b.Record(Event{Member: sel, Net: n, Outcome: Unanswered, Started: at(2 * time.Second), At: at(3 * time.Second), Dest: other2}, at(3*time.Second))
	answer(b, other[0], other1, 4*time.Second)
	assert.Equal(t, other[0].Tag, b.TrialOf(b.Member(sel), sel.Tag, n, time.Time{}, at(4*time.Second)).Move, "misses on two destinations move on any answer")

	b = setup()
	b.Record(Event{Member: sel, Net: n, Outcome: Failed, Started: at(2 * time.Second), At: at(2500 * time.Millisecond)}, at(2500*time.Millisecond))
	answer(b, other[0], other1, 3*time.Second)
	assert.Empty(t, b.TrialOf(b.Member(sel), sel.Tag, n, time.Time{}, at(3*time.Second)).Move, "a failure naming no destination isn't a second one")
}

// A repeat of a miss on a destination that never answered isn't counted, so
// it doesn't keep that destination fresh as a second one.
func TestTrialUncountedRepeatIsNoSecondDestination(t *testing.T) {
	const neverAnswered, silent, answered = 1, 2, 3
	b := NewBook(rules)
	rec := func(e Event) { e.Member, e.Net = sel, TCP; b.Record(e, e.At) }
	rec(Event{Outcome: Answered, Started: at(0), At: at(0), Dest: silent})
	rec(Event{Outcome: Unanswered, Started: at(500 * time.Millisecond), At: at(time.Second), Dest: neverAnswered})
	rec(Event{Outcome: Unanswered, Started: at(5500 * time.Millisecond), At: at(6 * time.Second), Dest: neverAnswered})
	rec(Event{Outcome: Unanswered, Started: at(9500 * time.Millisecond), At: at(10 * time.Second), Dest: silent})
	b.RecordTrial(Event{Member: other[0], Net: TCP, Outcome: Answered, Started: at(11 * time.Second), At: at(11 * time.Second), Dest: answered, TrialFor: sel}, at(11*time.Second))
	tr := b.TrialOf(b.Member(sel), sel.Tag, TCP, time.Time{}, at(11*time.Second))
	assert.Empty(t, tr.Move)
	assert.Equal(t, other[0].Tag, tr.Pending)
}

func TestTrialEvidenceGoesStale(t *testing.T) {
	b := NewBook(rules)
	rec := func(e Event) { e.Member, e.Net = sel, TCP; b.Record(e, e.At) }
	rec(Event{Outcome: Unanswered, Started: at(0), At: at(time.Second)})
	rec(Event{Outcome: Unanswered, Started: at(time.Second), At: at(2 * time.Second)})
	late := at(2*time.Second + rules.Fresh + time.Second)
	b.RecordTrial(Event{Member: other[0], Net: TCP, Outcome: Answered, Started: late, At: late, TrialFor: sel}, late)
	tr := b.TrialOf(b.Member(sel), sel.Tag, TCP, time.Time{}, late)
	assert.False(t, tr.Fresh)
	assert.Empty(t, tr.Move, "an answer after the misses went stale moves nothing")
	assert.Zero(t, tr.Misses)
}

// Misses to destinations not yet known, within Lateness, don't push out a
// miss that counts.
func TestUnknownDestinationBurstKeepsTheTrialMiss(t *testing.T) {
	b := NewBook(rules)
	b.Record(Event{Member: sel, Net: UDP, Outcome: Answered, Started: at(0), At: at(0), Dest: 1}, at(0))
	b.Record(Event{Member: sel, Net: UDP, Outcome: Unanswered, Started: at(time.Second), At: at(2 * time.Second), Dest: 1}, at(2*time.Second))
	now := at(2*time.Second + time.Millisecond)
	for i := range maxMisses + 8 {
		b.Record(Event{Member: sel, Net: UDP, Outcome: Unanswered, Started: at(time.Second), At: at(2 * time.Second), Dest: uint64(100 + i)}, now)
	}
	assert.True(t, b.TrialOf(b.Member(sel), sel.Tag, UDP, time.Time{}, now).Fresh)
}

// UDP misses on two known handles chain as retries anywhere within Window;
// on one handle, or an unknown one, only within UDPRetryWindow.
func TestUDPMissesOnNewHandlesChainPastTheRetryWindow(t *testing.T) {
	for _, tc := range []struct {
		name         string
		first, retry uint64
		want         int
	}{
		{"new handle", 1, 2, 2},
		{"same handle", 1, 1, 1},
		{"unknown handle", 0, 2, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := NewBook(rules)
			for _, d := range []uint64{1, 2} {
				b.Record(Event{Member: sel, Net: UDP, Outcome: Answered, Started: at(0), At: at(0), Dest: d}, at(0))
			}
			b.Record(Event{Member: sel, Net: UDP, Outcome: Unanswered, Started: at(time.Second), At: at(2500 * time.Millisecond), Dest: 1, Conn: tc.first}, at(2500*time.Millisecond))
			b.Record(Event{Member: sel, Net: UDP, Outcome: Unanswered, Started: at(10 * time.Second), At: at(11500 * time.Millisecond), Dest: 2, Conn: tc.retry}, at(11500*time.Millisecond))
			assert.Equal(t, tc.want, b.StreakOf(b.Member(sel), UDP, at(12*time.Second)).Count)
		})
	}
}

// A UDP run is to one destination while its every failure is a miss to it.
func TestStreakToOneDestination(t *testing.T) {
	for _, tc := range []struct {
		name    string
		second  Event
		wantOne bool
	}{
		{"two misses to it", Event{Outcome: Unanswered, Dest: 1}, true},
		{"a miss to another", Event{Outcome: Unanswered, Dest: 2}, false},
		{"a failure", Event{Outcome: Failed, Dest: 1}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := NewBook(rules)
			for _, d := range []uint64{1, 2} {
				b.Record(Event{Member: sel, Net: UDP, Outcome: Answered, Started: at(0), At: at(0), Dest: d}, at(0))
			}
			b.Record(Event{Member: sel, Net: UDP, Outcome: Unanswered, Started: at(time.Second), At: at(2500 * time.Millisecond), Dest: 1}, at(2500*time.Millisecond))
			e := tc.second
			e.Member, e.Net, e.Started, e.At = sel, UDP, at(3*time.Second), at(4500*time.Millisecond)
			b.Record(e, e.At)
			st := b.StreakOf(b.Member(sel), UDP, at(5*time.Second))
			require.Equal(t, rules.Limit, st.Count)
			assert.Equal(t, tc.wantOne, st.OneDestination)
			if tc.wantOne {
				assert.EqualValues(t, 1, st.Dest)
			}
		})
	}
}

// A miss to another destination counts against a run being to one
// destination though its attempt overlaps the counted one's: two sessions
// going silent at once through a dead relay aren't one silent far end.
func TestParallelMissToAnotherDestinationIsNotOneDestination(t *testing.T) {
	b := NewBook(rules)
	for _, d := range []uint64{1, 2} {
		b.Record(Event{Member: sel, Net: UDP, Outcome: Answered, Started: at(0), At: at(0), Dest: d}, at(0))
	}
	b.Record(Event{Member: sel, Net: UDP, Outcome: Unanswered, Started: at(time.Second), At: at(3 * time.Second), Dest: 1}, at(3*time.Second))
	b.Record(Event{Member: sel, Net: UDP, Outcome: Unanswered, Started: at(time.Second), At: at(3100 * time.Millisecond), Dest: 2}, at(3100*time.Millisecond))
	b.Record(Event{Member: sel, Net: UDP, Outcome: Unanswered, Started: at(4 * time.Second), At: at(5500 * time.Millisecond), Dest: 1}, at(5500*time.Millisecond))
	st := b.StreakOf(b.Member(sel), UDP, at(6*time.Second))
	require.Equal(t, rules.Limit, st.Count)
	assert.False(t, st.OneDestination)
}

// A miss an answer voids counts against a run being to one destination in
// neither report order: dropped at insert when the answer came first, voided
// when it came after.
func TestVoidedMissToAnotherDestinationLeavesTheRunToOne(t *testing.T) {
	streak := func(answerFirst bool) Streak {
		b := NewBook(rules)
		for _, d := range []uint64{1, 2} {
			b.Record(Event{Member: sel, Net: UDP, Outcome: Answered, Started: at(0), At: at(0), Dest: d}, at(0))
		}
		answer := Event{Member: sel, Net: UDP, Outcome: Answered, Started: at(1500 * time.Millisecond), At: at(2 * time.Second), Dest: 2}
		miss := Event{Member: sel, Net: UDP, Outcome: Unanswered, Started: at(time.Second), At: at(2500 * time.Millisecond), Dest: 2, Conn: 1}
		if answerFirst {
			b.Record(answer, at(2*time.Second))
			b.Record(miss, at(2500*time.Millisecond))
		} else {
			b.Record(miss, at(2500*time.Millisecond))
			b.Record(answer, at(2600*time.Millisecond))
		}
		b.Record(Event{Member: sel, Net: UDP, Outcome: Unanswered, Started: at(3 * time.Second), At: at(4500 * time.Millisecond), Dest: 1, Conn: 2}, at(4500*time.Millisecond))
		b.Record(Event{Member: sel, Net: UDP, Outcome: Unanswered, Started: at(5 * time.Second), At: at(6500 * time.Millisecond), Dest: 1, Conn: 3}, at(6500*time.Millisecond))
		return b.StreakOf(b.Member(sel), UDP, at(7*time.Second))
	}
	first, after := streak(true), streak(false)
	assert.Equal(t, first, after)
	assert.Equal(t, rules.Limit, first.Count)
	assert.True(t, first.OneDestination)
}

// TrialAnswerTo names the member of the earliest fresh trial answer to the
// destination from the bound on, whatever order the answers were reported in.
func TestTrialAnswerTo(t *testing.T) {
	const dest = 7
	from, now := at(10*time.Second), at(13*time.Second)
	answer := func(m Owner, seen time.Duration, d uint64) Event {
		return Event{Member: m, Net: UDP, Outcome: Answered, Started: at(seen - time.Second), At: at(seen), Dest: d, TrialFor: sel}
	}
	for _, tc := range []struct {
		name    string
		answers []Event
		now     time.Time
		want    string
	}{
		{"an answer from the bound on counts", []Event{answer(other[0], 10*time.Second, dest)}, now, "b"},
		{"an answer before the bound doesn't", []Event{answer(other[0], 9*time.Second, dest)}, now, ""},
		{"nor one to another destination", []Event{answer(other[0], 11*time.Second, dest+1)}, now, ""},
		{"the earliest wins", []Event{answer(other[0], 12*time.Second, dest), answer(other[1], 11*time.Second, dest)}, now, "c"},
		{"whatever the report order", []Event{answer(other[1], 11*time.Second, dest), answer(other[0], 12*time.Second, dest)}, now, "c"},
		{"a stale answer doesn't count", []Event{answer(other[0], 11*time.Second, dest)}, at(11*time.Second + rules.Fresh + time.Second), ""},
		{"nor the selection's own", []Event{answer(sel, 11*time.Second, dest)}, now, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := NewBook(rules)
			for _, e := range tc.answers {
				b.RecordTrial(e, e.At.Add(time.Second))
			}
			assert.Equal(t, tc.want, b.trialAnswerTo(b.Member(sel), sel.Tag, UDP, dest, from, time.Time{}, tc.now))
		})
	}
	t.Run("nor one from before the selection's since", func(t *testing.T) {
		b := NewBook(rules)
		b.RecordTrial(answer(other[0], 11*time.Second, dest), at(11*time.Second))
		assert.Empty(t, b.trialAnswerTo(b.Member(sel), sel.Tag, UDP, dest, from, at(12*time.Second), now))
	})
}

// A departure holds its member off for HoldOff, doubled for each earlier
// departure since its latest answer, up to 8 times; an answer ends it, and
// the next departure starts over.
func TestHoldOffDoublesPerUnansweredDeparture(t *testing.T) {
	b := NewBook(rules)
	m := b.Member(sel)
	assert.Zero(t, b.HoldOffUntil(m, UDP), "no departure, no hold-off")
	until := func(released time.Duration) time.Duration {
		b.Switch(UDP, sel, other[0], at(released), true)
		return b.HoldOffUntil(m, UDP).Sub(at(released))
	}
	assert.Equal(t, rules.HoldOff, until(10*time.Second))
	assert.Equal(t, 2*rules.HoldOff, until(30*time.Second), "a second departure with no answer between doubles it")
	assert.Equal(t, 4*rules.HoldOff, until(80*time.Second))
	assert.Equal(t, 8*rules.HoldOff, until(200*time.Second))
	assert.Equal(t, 8*rules.HoldOff, until(400*time.Second), "up to 8 times")
	assert.Zero(t, b.HoldOffUntil(m, TCP), "a hold-off is per network")

	b.Record(Event{Member: sel, Net: UDP, Outcome: Answered, Started: at(500 * time.Second), At: at(501 * time.Second), Dest: 1}, at(501*time.Second))
	assert.Zero(t, b.HoldOffUntil(m, UDP), "an answer ends it")
	assert.Equal(t, rules.HoldOff, until(600*time.Second), "the next departure starts over")
}

// An answer seen between two departures but reported after the second
// starts the count over as if reported first.
func TestHoldOffCountsDeparturesByWhenTheAnswerCame(t *testing.T) {
	for _, late := range []bool{false, true} {
		b := NewBook(rules)
		m := b.Member(sel)
		answer := Event{Member: sel, Net: UDP, Outcome: Answered, Started: at(14 * time.Second), At: at(15 * time.Second), Dest: 1}
		b.Switch(UDP, sel, other[0], at(10*time.Second), true)
		if !late {
			b.Record(answer, at(15*time.Second))
		}
		b.Switch(UDP, sel, other[0], at(16*time.Second), true)
		if late {
			b.Record(answer, at(17*time.Second))
		}
		assert.Equal(t, at(16*time.Second).Add(rules.HoldOff), b.HoldOffUntil(m, UDP), "answer reported late=%v", late)
	}
}

// A departed member's live run puts it on probation from its first counted
// failure, unless the run is one destination's UDP misses alone, which a
// trial decides; an answer ends the departure and the probation.
func TestProbationFromTheFirstCountedFailure(t *testing.T) {
	answer := func(m Owner, n Net, seen time.Duration, dest uint64) Event {
		return Event{Member: m, Net: n, Outcome: Answered, Started: at(seen - time.Second), At: at(seen), Dest: dest}
	}
	failed := func(n Net, o Outcome, seen time.Duration, dest uint64) Event {
		return Event{Member: sel, Net: n, Outcome: o, Started: at(seen - 2*time.Second), Waiting: at(seen - 2*time.Second), At: at(seen), Dest: dest}
	}
	now := at(30 * time.Second)
	t.Run("a TCP failure", func(t *testing.T) {
		b := NewBook(rules)
		b.Switch(TCP, sel, other[0], at(10*time.Second), true)
		assert.Zero(t, b.ProbationAt(b.Member(sel), TCP, time.Time{}, now), "no failure yet")
		b.Record(failed(TCP, Unanswered, 25*time.Second, 0), at(25*time.Second))
		assert.Equal(t, at(25*time.Second), b.ProbationAt(b.Member(sel), TCP, time.Time{}, now))
		b.Record(answer(sel, TCP, 28*time.Second, 0), at(28*time.Second))
		assert.Zero(t, b.ProbationAt(b.Member(sel), TCP, time.Time{}, now), "an answer ends it")
	})
	t.Run("a run from before the return", func(t *testing.T) {
		b := NewBook(rules)
		b.Record(failed(TCP, Unanswered, 9*time.Second, 0), at(9*time.Second))
		b.Switch(TCP, sel, other[0], at(10*time.Second), true)
		returned := at(12 * time.Second)
		assert.Zero(t, b.ProbationAt(b.Member(sel), TCP, returned, at(13*time.Second)), "a failure before it came back doesn't count")
		b.Record(failed(TCP, Unanswered, 15*time.Second, 0), at(15*time.Second))
		assert.Zero(t, b.ProbationAt(b.Member(sel), TCP, returned, at(16*time.Second)), "nor does a run it began, now the limit's")
	})
	t.Run("not departed", func(t *testing.T) {
		b := NewBook(rules)
		b.Record(failed(TCP, Unanswered, 25*time.Second, 0), at(25*time.Second))
		assert.Zero(t, b.ProbationAt(b.Member(sel), TCP, time.Time{}, now))
	})
	t.Run("a UDP miss to one destination", func(t *testing.T) {
		b := NewBook(rules)
		b.Record(answer(sel, UDP, 5*time.Second, 1), at(5*time.Second))
		b.Switch(UDP, sel, other[0], at(10*time.Second), true)
		b.Record(failed(UDP, Unanswered, 25*time.Second, 1), at(25*time.Second))
		assert.Zero(t, b.ProbationAt(b.Member(sel), UDP, time.Time{}, now), "left to a trial")
		b.Record(failed(UDP, Failed, 26*time.Second, 1), at(26*time.Second))
		assert.Equal(t, at(25*time.Second), b.ProbationAt(b.Member(sel), UDP, time.Time{}, now), "a failure besides makes it count")
	})
}

// A member forgotten after another took over from it on UDP is collectable:
// its heir keeps the destinations that answered through it and nothing else.
func TestForgottenPredecessorIsCollectable(t *testing.T) {
	b := NewBook(rules)
	b.Record(Event{Member: sel, Net: UDP, Outcome: Answered, Started: at(0), At: at(time.Second), Dest: 1}, at(time.Second))
	b.Record(Event{Member: sel, Net: UDP, Outcome: Unanswered, Started: at(2 * time.Second), At: at(3 * time.Second), Dest: 1}, at(3*time.Second))
	b.Switch(UDP, sel, other[0], at(4*time.Second), true)
	gone := weakLog(b, sel)
	b.Forget(sel.Tag)
	runtime.GC()
	assert.True(t, gone.Value() == nil, "the forgotten member's log is still reachable")
	assert.True(t, b.Known(other[0], UDP, 1, at(5*time.Second)), "the heir knows what answered through it")
}

// weakLog returns a weak pointer to what b holds on m, made in a frame of its
// own so no stack slot of the caller's keeps it alive.
//
//go:noinline
func weakLog(b *Book, m Owner) weak.Pointer[Member] {
	return weak.Make(b.logs[m])
}

// An answer that voids every failure and miss kept apart, but none of those
// folded early past maxEvents, leaves the run they make.
func TestAnswerVoidingOnlyWhatWasKeptLeavesTheFoldedRun(t *testing.T) {
	rec := func(b *Book, e Event, now time.Time) { e.Member, e.Net = sel, TCP; b.Record(e, now) }
	s := func(d float64) time.Time { return at(time.Duration(d * float64(time.Second))) }
	burst, quiet := NewBook(rules), NewBook(rules)
	for _, b := range []*Book{burst, quiet} {
		rec(b, Event{Outcome: Failed, Started: s(1), At: s(2)}, s(2))
		rec(b, Event{Outcome: Failed, Started: s(3), At: s(4)}, s(4))
	}
	// Enough misses to fold both failures early.
	for i := range maxEvents {
		started := s(5).Add(time.Duration(i) * time.Millisecond)
		rec(burst, Event{Outcome: Unanswered, Started: started, At: started.Add(time.Second), Dest: uint64(i + 1)}, s(9))
	}
	// A reply on a conn opened before both failures voids every miss and
	// neither failure.
	for _, b := range []*Book{burst, quiet} {
		rec(b, Event{Outcome: Answered, Started: s(0.5), At: s(9)}, s(9))
	}
	want := quiet.StreakOf(quiet.Member(sel), TCP, s(9))
	require.Equal(t, 2, want.Count)
	assert.Equal(t, want, burst.StreakOf(burst.Member(sel), TCP, s(9)))
}

// A Silent TCP failure is voided by an answer on any attempt begun after its
// own, even one begun before it was seen; another only by one begun after it
// was seen.
func TestSilentFailureVoidedByAnswerOnALaterAttempt(t *testing.T) {
	for _, silent := range []bool{true, false} {
		b := NewBook(rules)
		b.Record(Event{Member: sel, Net: TCP, Outcome: Failed, Started: at(0), At: at(10 * time.Second), Dest: 7, Silent: silent},
			at(10*time.Second))
		b.Record(Event{Member: sel, Net: TCP, Outcome: Answered, Started: at(time.Second), At: at(8 * time.Second), Dest: 8},
			at(10500*time.Millisecond))
		want := 1
		if silent {
			want = 0
		}
		assert.Equal(t, want, b.StreakOf(b.Member(sel), TCP, at(11*time.Second)).Count, "silent: %v", silent)
	}
}

// An answer that voids a Silent failure folded early past maxEvents, on an
// attempt begun before the failure was seen, voids the run it made.
func TestAnswerVoidingAFoldedSilentFailureVoidsTheRun(t *testing.T) {
	rec := func(b *Book, e Event, now time.Time) { e.Member, e.Net = sel, TCP; b.Record(e, now) }
	s := func(d float64) time.Time { return at(time.Duration(d * float64(time.Second))) }
	burst, quiet := NewBook(rules), NewBook(rules)
	for _, b := range []*Book{burst, quiet} {
		rec(b, Event{Outcome: Failed, Started: s(1), At: s(2), Silent: true}, s(2))
	}
	for i := range maxEvents {
		started := s(5).Add(time.Duration(i) * time.Millisecond)
		rec(burst, Event{Outcome: Unanswered, Started: started, At: started.Add(time.Second), Dest: uint64(i + 1)}, s(9))
	}
	for _, b := range []*Book{burst, quiet} {
		rec(b, Event{Outcome: Answered, Started: s(1.5), At: s(9)}, s(9))
	}
	want := quiet.StreakOf(quiet.Member(sel), TCP, s(9))
	require.Zero(t, want.Count)
	assert.Equal(t, want, burst.StreakOf(burst.Member(sel), TCP, s(9)))
}

// A repeat miss on a destination that never answered through the selection
// completes a pending move to a member whose trial answered that destination,
// as it shows the selection's route failing, not the destination; one whose
// trial answered elsewhere still waits for a miss on another destination.
func TestTrialRepeatMissCompletesAMoveToAMemberThatAnsweredItsDestination(t *testing.T) {
	const neverAnswered, elsewhere = 1, 2
	for _, answered := range []uint64{neverAnswered, elsewhere} {
		b := NewBook(rules)
		rec := func(e Event) { e.Member, e.Net = sel, TCP; b.Record(e, e.At) }
		rec(Event{Outcome: Unanswered, Started: at(time.Second), At: at(2 * time.Second), Dest: neverAnswered})
		b.RecordTrial(Event{Member: other[0], Net: TCP, Outcome: Answered, Started: at(3 * time.Second), At: at(3 * time.Second), Dest: answered, TrialFor: sel}, at(3*time.Second))
		tr := b.TrialOf(b.Member(sel), sel.Tag, TCP, time.Time{}, at(3*time.Second))
		require.Empty(t, tr.Move, "answered %d", answered)
		require.Equal(t, other[0].Tag, tr.Pending, "answered %d", answered)
		rec(Event{Outcome: Unanswered, Started: at(4 * time.Second), At: at(6 * time.Second), Dest: neverAnswered})
		want := ""
		if answered == neverAnswered {
			want = other[0].Tag
		}
		assert.Equal(t, want, b.TrialOf(b.Member(sel), sel.Tag, TCP, time.Time{}, at(6*time.Second)).Move, "answered %d", answered)
	}
}
