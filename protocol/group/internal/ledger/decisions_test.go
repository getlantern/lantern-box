package ledger

import (
	"cmp"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// This file checks the Book's decisions against eventOracle, which is
// written from the rules alone and shares none of the Book's code: it keeps
// every event it is given and judges them in event-time order, a switch and
// its inheritance included, however late each report came.

// evKind is the kind of an event delivered to both.
type evKind uint8

const (
	evOutcome evKind = iota // a failure, miss or answer
	evTrial                 // a trial outcome for sel
	evSwitch                // n's selection moves from owner to sel at t
	evDepart                // owner is released as n's selection at t
	evEra                   // a network change or pause starts an era at t
	evOutage                // an outage is suspected (open), or ends at t
)

type schedEvent struct {
	kind    evKind
	e       Event
	owner   Owner
	net     Net
	t       time.Time // when a switch, departure or outage's end happened
	open    bool      // for an outage, whether it began rather than ended
	deliver time.Time
}

func (s schedEvent) String() string {
	switch s.kind {
	case evOutcome, evTrial:
		k := "out"
		if s.kind == evTrial {
			k = "trial"
		}
		return fmt.Sprintf("%s{%s %v o=%v st=%v w=%v at=%v d=%d c=%d @%v}", k, s.e.Member.Tag, s.e.Net, s.e.Outcome,
			s.e.Started.Sub(t0), s.e.Waiting.Sub(t0), s.e.At.Sub(t0), s.e.Dest, s.e.Conn, s.deliver.Sub(t0))
	case evSwitch:
		return fmt.Sprintf("switch{%s->%s %v t=%v}", s.owner.Tag, sel.Tag, s.net, s.t.Sub(t0))
	case evEra:
		return fmt.Sprintf("era{t=%v}", s.t.Sub(t0))
	case evOutage:
		return fmt.Sprintf("outage{open=%v t=%v}", s.open, s.t.Sub(t0))
	default:
		return fmt.Sprintf("depart{%s %v t=%v}", s.owner.Tag, s.net, s.t.Sub(t0))
	}
}

// eventOracle judges by the rules, in event-time order.
type eventOracle struct {
	r        Rules
	outcomes []Event
	trials   []Event
	switches []schedEvent
	departs  []schedEvent
	// eraStart is when the latest era began: no failure, miss or trial
	// outcome of an attempt begun before it counts.
	eraStart time.Time
	// since is when sel became the selection: no miss or trial outcome
	// seen before it counts toward a trial.
	since time.Time
	// outageOpen is set while an outage is suspected, and outageEnd is when
	// the latest one ended: no failure begun before it counts toward a
	// streak, nor any while one is open, and no failed trial begun before it
	// holds back trials.
	outageOpen bool
	outageEnd  time.Time
}

func (o *eventOracle) inEra(e Event) bool { return !e.Started.Before(o.eraStart) }

func (o *eventOracle) answers(m Owner, n Net) []Event {
	var out []Event
	for _, e := range o.outcomes {
		if e.Member == m && e.Net == n && e.Outcome == Answered {
			out = append(out, e)
		}
	}
	return out
}

func (o *eventOracle) lastAnswer(m Owner, n Net) (at, started time.Time) {
	for _, a := range o.answers(m, n) {
		if a.At.After(at) {
			at = a.At
		}
		if a.Started.After(started) {
			started = a.Started
		}
	}
	return at, started
}

// known reports whether dest answered through m on n before asOf, or, on
// UDP, was answered through the member n's selection moved from by the time
// of the latest switch to m no later than asOf, of two at once the one made
// last.
func (o *eventOracle) known(m Owner, n Net, dest uint64, asOf time.Time) bool {
	if dest == 0 {
		return false
	}
	for _, a := range o.answers(m, n) {
		if a.Dest == dest && a.At.Before(asOf) {
			return true
		}
	}
	var latest *schedEvent
	for i := range o.switches {
		sw := &o.switches[i]
		if n == UDP && sw.net == n && m == sel && !sw.t.After(asOf) && (latest == nil || !sw.t.Before(latest.t)) {
			latest = sw
		}
	}
	if latest == nil {
		return false
	}
	for _, a := range o.answers(latest.owner, n) {
		if a.Dest == dest && !a.At.After(latest.t) {
			return true
		}
	}
	return false
}

// voided reports whether an answer of m's shows m served after e failed.
func (o *eventOracle) voided(m Owner, n Net, e Event) bool {
	at, started := o.lastAnswer(m, n)
	switch {
	case e.Outcome == Unanswered:
		w := e.Waiting
		if w.IsZero() {
			w = e.Started
		}
		return at.After(w)
	case n == TCP && e.Silent:
		w := e.Waiting
		if w.IsZero() {
			w = e.Started
		}
		return started.After(w)
	case n == TCP:
		return started.After(e.At)
	default:
		return at.After(e.At)
	}
}

func eventOrder(a, b Event) int {
	trial := func(e Event) int {
		if e.TrialFor != (Owner{}) {
			return 1
		}
		return 0
	}
	return cmp.Or(a.At.Compare(b.At), b.Started.Compare(a.Started), cmp.Compare(trial(a), trial(b)),
		cmp.Compare(a.Outcome, b.Outcome), a.Waiting.Compare(b.Waiting), cmp.Compare(a.Dest, b.Dest),
		strings.Compare(a.Member.Tag, b.Member.Tag), cmp.Compare(a.Conn, b.Conn), cmp.Compare(boolInt(a.Silent), boolInt(b.Silent)))
}

// oracleStreak is m's run on n live at now: whether it has reached the
// limit, and when; and whether every failure in it is a UDP miss to one
// destination, and which.
type oracleStreak struct {
	atLimit, oneDest bool
	limitAt          time.Time
	dest             uint64
	// count, firstAt and onlyOneDest describe the live run whether or not
	// it reached the limit.
	count       int
	firstAt     time.Time
	onlyOneDest bool
}

// streak returns m's run on n live at now: consecutive counted failures,
// each begun after the previous was seen, UDP ones within UDPRetryWindow
// start to start unless both are misses on different known handles, gaps
// under Window.
func (o *eventOracle) streak(m Owner, n Net, now time.Time) oracleStreak {
	var evs []Event
	for _, e := range o.outcomes {
		if e.Member == m && e.Net == n && e.Outcome != Answered && o.inEra(e) && !o.outageOpen && !e.Started.Before(o.outageEnd) {
			evs = append(evs, e)
		}
	}
	slices.SortFunc(evs, eventOrder)
	at, _ := o.lastAnswer(m, n)
	count := 0
	var last, first Event
	reached := false
	var limitAt time.Time
	var dests map[uint64]bool
	onlyMisses := true
	for _, e := range evs {
		if o.voided(m, n, e) || n == UDP && e.Outcome == Unanswered && !o.known(m, n, e.Dest, e.Started) {
			continue
		}
		if count > 0 && max(0, e.At.Sub(last.At)) >= o.r.Window {
			count, reached, limitAt = 0, false, time.Time{}
		}
		restart := func() { count, dests, onlyMisses, first = 1, map[uint64]bool{}, true, e }
		if count > 0 {
			dests[e.Dest] = true
			onlyMisses = onlyMisses && e.Outcome == Unanswered && e.Dest != 0
		}
		switch {
		case count == 0:
			restart()
		case n == TCP && (e.Outcome == Unanswered || e.Silent) && (last.Outcome == Unanswered || last.Silent) && e.Dest != 0 && e.Dest == last.Dest &&
			!o.known(m, n, e.Dest, e.Started) && !o.known(m, n, last.Dest, last.Started) && !at.IsZero() && e.At.Sub(at) < o.r.Window:
			continue
		case !e.Started.After(last.At):
			continue
		case n == UDP && e.Started.Sub(last.Started) > o.r.UDPRetryWindow &&
			!(e.Outcome == Unanswered && last.Outcome == Unanswered && e.Conn != 0 && last.Conn != 0 && e.Conn != last.Conn):
			restart()
			reached, limitAt = false, time.Time{}
		default:
			count++
		}
		dests[e.Dest] = true
		onlyMisses = onlyMisses && e.Outcome == Unanswered && e.Dest != 0
		last = e
		if count == o.r.Limit {
			limitAt = e.At
		}
		if count >= o.r.Limit {
			reached = true
		}
	}
	live := count > 0 && max(0, now.Sub(last.At)) < o.r.Window
	st := oracleStreak{atLimit: live && reached, limitAt: limitAt}
	if live {
		st.count, st.firstAt, st.onlyOneDest = count, first.At, n == UDP && onlyMisses && len(dests) == 1
	}
	if st.atLimit && n == UDP && onlyMisses && len(dests) == 1 {
		st.oneDest = true
		for d := range dests {
			st.dest = d
		}
	}
	return st
}

// oracleTrial is what the trial rules say of trials for sel on n: the
// member the first move goes to, or "", and the trials that failed, with
// their destinations in event order.
type oracleTrial struct {
	move string
	// moveAt is when the outcome that completed the move was seen.
	moveAt time.Time
	// failures counts every admitted trial failure; failedDests holds those
	// begun since the latest outage ended, which hold back trials.
	failures    int
	failedDests []uint64
}

// admittedTrials returns the trial outcomes for sel on n that count: in the
// era, through another member, seen no earlier than sel's last answer or
// since sel became the selection, and, for one left unanswered, not since
// answered through its own member.
func (o *eventOracle) admittedTrials(n Net) []Event {
	selAt, _ := o.lastAnswer(sel, n)
	var out []Event
	for _, e := range o.trials {
		if e.Net != n || e.Member.Tag == sel.Tag || !o.inEra(e) || selAt.After(e.At) || e.At.Before(o.since) {
			continue
		}
		if e.Outcome == Unanswered {
			w := e.Waiting
			if w.IsZero() {
				w = e.Started
			}
			if own, _ := o.lastAnswer(e.Member, n); own.After(w) {
				continue
			}
		}
		out = append(out, e)
	}
	slices.SortFunc(out, eventOrder)
	return out
}

// trial returns what the trial rules say at now of trials for sel on n,
// every admitted outcome considered.
func (o *eventOracle) trial(n Net, now time.Time) oracleTrial {
	type item struct {
		e     Event
		trial bool
	}
	var items []item
	for _, e := range o.outcomes {
		if e.Member != sel || e.Net != n || e.Outcome == Answered || !o.inEra(e) || o.voided(sel, n, e) || e.At.Before(o.since) {
			continue
		}
		if n == UDP && e.Outcome == Unanswered && !o.known(sel, n, e.Dest, e.Started) {
			continue
		}
		items = append(items, item{e, false})
	}
	for _, e := range o.admittedTrials(n) {
		items = append(items, item{e, true})
	}
	slices.SortFunc(items, func(a, b item) int { return eventOrder(a.e, b.e) })
	fresh := func(later, earlier time.Time) bool { return later.Sub(earlier) <= o.r.Fresh }
	var (
		misses                 []time.Time
		due                    *Event
		prev                   *Event
		prevKnown              bool
		pending                string
		pendingAt, pendingLast time.Time
		pendingAnswered        []uint64
		counted                []Event
		t                      oracleTrial
	)
	// destRuleAllows applies the destination rule as stated: if the
	// counted misses fresh at at name exactly one distinct destination,
	// answered must include it.
	destRuleAllows := func(at time.Time, answered []uint64) bool {
		named := map[uint64]struct{}{}
		for _, m := range counted {
			if m.Dest != 0 && max(0, at.Sub(m.At)) < o.r.Fresh {
				named[m.Dest] = struct{}{}
			}
		}
		if len(named) != 1 {
			return true
		}
		for d := range named {
			return slices.Contains(answered, d)
		}
		return true
	}
	freshCount := func(at time.Time) int {
		k := 0
		for _, m := range misses {
			if max(0, at.Sub(m)) < o.r.Fresh {
				k++
			}
		}
		return k
	}
	for _, it := range items {
		e := it.e
		if !it.trial {
			destKnown := n == UDP && e.Outcome == Unanswered || o.known(sel, n, e.Dest, e.Started)
			repeat := !destKnown && e.Dest != 0 && prev != nil && !prevKnown && prev.Dest == e.Dest && fresh(e.At, prev.At)
			ee := e
			prev, prevKnown = &ee, destKnown
			if e.Outcome == Unanswered {
				due = &ee
			}
			// An uncounted repeat completes a pending move only to a member
			// that answered its destination.
			if repeat && (pending == "" || !slices.Contains(pendingAnswered, e.Dest)) {
				continue
			}
			if !repeat {
				counted = append(counted, ee)
				if destKnown && e.Outcome == Unanswered {
					misses = slices.Repeat([]time.Time{e.At}, o.r.Limit)
				} else {
					misses = append(misses, e.At)
				}
				if len(misses) > o.r.Limit {
					misses = misses[len(misses)-o.r.Limit:]
				}
				if e.Outcome == Failed && freshCount(e.At) >= o.r.Limit {
					due = &ee
				}
			}
			if pending != "" && e.Started.After(pendingAt) && destRuleAllows(e.At, pendingAnswered) {
				// The first move stands.
				if t.move == "" && fresh(e.At, pendingLast) && fresh(now, e.At) {
					t.move, t.moveAt = pending, e.At
				}
				pending = ""
			}
			continue
		}
		switch {
		case e.Outcome != Answered:
			t.failures++
			if !e.Started.Before(o.outageEnd) {
				t.failedDests = append(t.failedDests, e.Dest)
			}
			if pending == e.Member.Tag {
				pending = ""
			}
		case due == nil || !fresh(e.At, due.At):
		case t.failures > 0 || freshCount(e.At) < o.r.Limit || !destRuleAllows(e.At, []uint64{e.Dest}):
			if pending != e.Member.Tag || !fresh(e.At, pendingLast) {
				pending, pendingAt, pendingAnswered = e.Member.Tag, e.At, nil
			}
			pendingLast = e.At
			pendingAnswered = append(pendingAnswered, e.Dest)
		case t.move == "" && fresh(now, e.At):
			t.move, t.moveAt = e.Member.Tag, e.At
		}
	}
	return t
}

// heldMove returns the member a trial moves sel to on n at now while sel's
// live run is at the limit on one destination's misses alone: the trial
// rules' move if completed before the limit, else the earliest whose trial
// answered that destination, seen since the limit and fresh, or ""; and
// whether the hold's rule, not the trial rules, named it.
func (o *eventOracle) heldMove(n Net, now time.Time) (string, bool) {
	st := o.streak(sel, n, now)
	if !st.oneDest {
		return "", false
	}
	if tr := o.trial(n, now); tr.move != "" && tr.moveAt.Before(st.limitAt) {
		return tr.move, false
	}
	for _, e := range o.admittedTrials(n) {
		if e.Outcome == Answered && e.Dest == st.dest && !e.At.Before(st.limitAt) && now.Sub(e.At) <= o.r.Fresh {
			return e.Member.Tag, true
		}
	}
	return "", false
}

// holdOffUntil returns when m's departure on n stops holding it off: HoldOff
// after its latest release, doubled for each earlier release since its latest
// answer, up to 8 times; zero if it isn't departed.
func (o *eventOracle) holdOffUntil(m Owner, n Net) time.Time {
	dep := o.departedAt(m, n)
	if dep.IsZero() {
		return time.Time{}
	}
	at, _ := o.lastAnswer(m, n)
	k := 0
	for _, d := range o.departs {
		if d.owner == m && d.net == n && !at.After(d.t) {
			k++
		}
	}
	return dep.Add(o.r.HoldOff * time.Duration(min(1<<(k-1), 8)))
}

// probationAt returns when m's live run on n began if m is departed there,
// the run began at or after since, and it isn't one destination's UDP misses
// alone; else zero.
func (o *eventOracle) probationAt(m Owner, n Net, since, now time.Time) time.Time {
	if o.departedAt(m, n).IsZero() {
		return time.Time{}
	}
	st := o.streak(m, n, now)
	if st.count == 0 || st.firstAt.Before(since) || st.onlyOneDest {
		return time.Time{}
	}
	return st.firstAt
}

// departedAt returns when m was last released as n's selection, if it hasn't
// answered on n since, whatever era began meanwhile; else zero.
func (o *eventOracle) departedAt(m Owner, n Net) time.Time {
	var dep time.Time
	for _, d := range o.departs {
		if d.owner == m && d.net == n && d.t.After(dep) {
			dep = d.t
		}
	}
	if at, _ := o.lastAnswer(m, n); at.After(dep) {
		return time.Time{}
	}
	return dep
}

type decisions struct {
	Move [2]string
	// MoveAt is when the outcome that completed Move was seen, from t0.
	MoveAt [2]time.Duration
	// HeldMove is the move of sel held for a trial on its run's one
	// destination, and HeldMoveByHold whether the hold's rule named it.
	HeldMove       [2]string
	HeldMoveByHold [2]bool
	Failed         [2]bool
	Failures       [2]int
	FailedDests    [2]string
	AtLimit        [3][2]bool
	// LimitAt is when a run at the limit reached it, from t0.
	LimitAt [3][2]time.Duration
	// OneDest holds a run at the limit to a trial instead of a release, and
	// Dest is that one destination.
	OneDest [3][2]bool
	Dest    [3][2]uint64
	// DepartedAt is when a member being left was released, from t0, or -1;
	// HoldOffUntil is when its departure stops holding it off, and
	// ProbationAt when its run began if it is on probation.
	DepartedAt   [3][2]time.Duration
	HoldOffUntil [3][2]time.Duration
	ProbationAt  [3][2]time.Duration
}

func sinceT0(t time.Time) time.Duration {
	if t.IsZero() {
		return -1
	}
	return t.Sub(t0)
}

func bookDecisions(b *Book, since, now time.Time) decisions {
	var d decisions
	for n := range Net(2) {
		tr := b.TrialOf(b.Member(sel), sel.Tag, n, since, now)
		d.Move[n], d.Failures[n], d.FailedDests[n] = tr.Move, tr.Failures(), fmt.Sprint(tr.failedDests)
		d.Failed[n] = tr.Failed
		d.MoveAt[n] = sinceT0(tr.MoveAt)
		for i, m := range owners {
			st := b.StreakOf(b.Member(m), n, now)
			d.AtLimit[i][n] = st.Count >= rules.Limit || !st.LimitAt.IsZero()
			if d.AtLimit[i][n] {
				d.LimitAt[i][n] = sinceT0(st.LimitAt)
			}
			if d.OneDest[i][n] = d.AtLimit[i][n] && st.OneDestination; d.OneDest[i][n] {
				d.Dest[i][n] = st.Dest
				if m == sel {
					d.HeldMove[n], d.HeldMoveByHold[n] = b.HeldMove(b.Member(sel), sel.Tag, n, st.Dest, st.LimitAt, since, now)
				}
			}
			d.DepartedAt[i][n] = sinceT0(b.departedAt(b.Member(m), n))
			d.HoldOffUntil[i][n] = sinceT0(b.HoldOffUntil(b.Member(m), n))
			d.ProbationAt[i][n] = sinceT0(b.ProbationAt(b.Member(m), n, since, now))
		}
	}
	return d
}

func oracleDecisions(o *eventOracle, now time.Time) decisions {
	var d decisions
	for n := range Net(2) {
		tr := o.trial(n, now)
		d.Move[n], d.Failures[n], d.FailedDests[n] = tr.move, len(tr.failedDests), fmt.Sprint(tr.failedDests)
		d.Failed[n] = tr.failures > 0
		d.MoveAt[n] = sinceT0(tr.moveAt)
		d.HeldMove[n], d.HeldMoveByHold[n] = o.heldMove(n, now)
		for i, m := range owners {
			st := o.streak(m, n, now)
			d.AtLimit[i][n], d.OneDest[i][n], d.Dest[i][n] = st.atLimit, st.oneDest, st.dest
			if st.atLimit {
				d.LimitAt[i][n] = sinceT0(st.limitAt)
			}
			d.DepartedAt[i][n] = sinceT0(o.departedAt(m, n))
			d.HoldOffUntil[i][n] = sinceT0(o.holdOffUntil(m, n))
			d.ProbationAt[i][n] = sinceT0(o.probationAt(m, n, o.since, now))
		}
	}
	return d
}

// randomDelayedSchedule returns a schedule on one network of outcomes,
// trial outcomes, switches, departures, eras and outages. Outcomes are
// reported up to Lateness late; the rest are the group's own acts, delivered
// when they happen.
func randomDelayedSchedule(r *rand.Rand, n, span int) []schedEvent {
	nt := Net(r.IntN(2))
	evs := make([]schedEvent, 1+r.IntN(n))
	for i := range evs {
		var s schedEvent
		switch k := r.IntN(20); {
		case k < 9:
			s = schedEvent{kind: evOutcome, e: randomEvent(r, nt, sel, span)}
		case k < 13:
			s = schedEvent{kind: evOutcome, e: randomEvent(r, nt, other[r.IntN(len(other))], span)}
		case k < 16:
			e := randomEvent(r, nt, other[r.IntN(len(other))], span)
			e.TrialFor = sel
			s = schedEvent{kind: evTrial, e: e}
		case k < 17:
			s = schedEvent{kind: evEra, t: at(time.Duration(r.IntN(span)) * time.Second)}
		case k < 18:
			s = schedEvent{kind: evSwitch, owner: other[r.IntN(len(other))], net: nt, t: at(time.Duration(r.IntN(span)) * time.Second)}
		default:
			s = schedEvent{kind: evDepart, owner: owners[r.IntN(len(owners))], net: nt, t: at(time.Duration(r.IntN(span)) * time.Second)}
		}
		if s.kind == evOutcome || s.kind == evTrial {
			s.deliver = s.e.At.Add(time.Duration(r.IntN(int(rules.Lateness/time.Second)+1)) * time.Second)
		} else {
			s.deliver = s.t
		}
		evs[i] = s
	}
	r.Shuffle(len(evs), func(i, j int) { evs[i], evs[j] = evs[j], evs[i] })
	// Drawn after the rest, so a seed's other events stay as they were.
	for range r.IntN(3) {
		o := schedEvent{kind: evOutage, open: r.IntN(2) == 0, t: at(time.Duration(r.IntN(span)) * time.Second)}
		o.deliver = o.t
		evs = append(evs, o)
	}
	slices.SortStableFunc(evs, func(a, b schedEvent) int { return a.deliver.Compare(b.deliver) })
	return evs
}

// randomHeldSchedule returns a UDP schedule around one hold: sel answers a
// destination, then misses it on successive attempts, some on new handles,
// while trials through the others go to it or elsewhere; sel may answer it
// again, ending the hold, an era may begin, and an outage may be suspected
// around the trials and end. Outcomes are reported up to Lateness late.
func randomHeldSchedule(r *rand.Rand) []schedEvent {
	sec := func(k int) time.Duration { return time.Duration(k) * time.Second }
	dest := uint64(1 + r.IntN(2))
	elsewhere := 3 - dest
	base := sec(1 + r.IntN(10))
	var evs []schedEvent
	outcome := func(e Event) {
		e.Net = UDP
		evs = append(evs, schedEvent{kind: evOutcome, e: e})
	}
	outcome(Event{Member: sel, Outcome: Answered, Started: at(base - time.Second), At: at(base), Dest: dest})
	if r.IntN(3) == 0 {
		outcome(Event{Member: sel, Outcome: Answered, Started: at(base - time.Second), At: at(base), Dest: elsewhere})
	}
	seen := base
	var misses []time.Duration
	for range 2 + r.IntN(2) {
		started := seen + sec(r.IntN(3))
		waiting := started + sec(r.IntN(2))
		seen = waiting + sec(1+r.IntN(3))
		d := dest
		if r.IntN(5) == 0 {
			d = elsewhere
		}
		outcome(Event{Member: sel, Outcome: Unanswered, Started: at(started), Waiting: at(waiting), At: at(seen), Dest: d,
			Conn: uint64(r.IntN(3))})
		misses = append(misses, seen)
	}
	var trialsAt []time.Duration
	for range 1 + r.IntN(3) {
		seenAt := misses[r.IntN(len(misses))] + sec(r.IntN(5)-2)
		trialsAt = append(trialsAt, seenAt)
		d := dest
		if r.IntN(4) == 0 {
			d = elsewhere
		}
		o := Answered
		if r.IntN(3) == 0 {
			o = Outcome(1 + r.IntN(2))
		}
		e := Event{Member: other[r.IntN(len(other))], Net: UDP, Outcome: o, Started: at(seenAt - time.Second),
			Waiting: at(seenAt - time.Second), At: at(seenAt), Dest: d, TrialFor: sel}
		evs = append(evs, schedEvent{kind: evTrial, e: e})
	}
	if r.IntN(3) == 0 {
		answer := misses[r.IntN(len(misses))] + sec(r.IntN(4))
		outcome(Event{Member: sel, Outcome: Answered, Started: at(answer - time.Second), At: at(answer), Dest: dest})
	}
	if r.IntN(6) == 0 {
		evs = append(evs, schedEvent{kind: evEra, t: at(seen - sec(r.IntN(6)))})
	}
	for i := range evs {
		if s := &evs[i]; s.kind == evEra {
			s.deliver = s.t
		} else {
			s.deliver = s.e.At.Add(sec(r.IntN(int(rules.Lateness/time.Second) + 1)))
		}
	}
	r.Shuffle(len(evs), func(i, j int) { evs[i], evs[j] = evs[j], evs[i] })
	// Drawn after the rest, so a seed's other events stay as they were: an
	// outage opened around a trial, as when every member failed its probe,
	// and ended a few seconds after it.
	if r.IntN(3) == 0 {
		first := trialsAt[r.IntN(len(trialsAt))]
		open, end := at(first-sec(1+r.IntN(3))), at(first+sec(r.IntN(8)))
		evs = append(evs, schedEvent{kind: evOutage, open: true, t: open, deliver: open},
			schedEvent{kind: evOutage, t: end, deliver: end})
	}
	slices.SortStableFunc(evs, func(a, b schedEvent) int { return a.deliver.Compare(b.deliver) })
	return evs
}

// deliver makes s on the book, at its delivery time, and on the oracle, if
// the book took it.
func deliver(b *Book, o *eventOracle, s schedEvent) {
	switch s.kind {
	case evOutcome:
		late := b.late
		b.Record(s.e, s.deliver)
		if b.late == late {
			o.outcomes = append(o.outcomes, s.e)
		}
	case evTrial:
		late := b.late
		b.RecordTrial(s.e, s.deliver)
		if b.late == late {
			o.trials = append(o.trials, s.e)
		}
	case evSwitch:
		b.Switch(s.net, s.owner, sel, s.t, false)
		o.switches = append(o.switches, s)
	case evDepart:
		b.Switch(s.net, s.owner, Owner{Tag: "released-to"}, s.t, true)
		o.departs = append(o.departs, s)
	case evEra:
		b.NewEra(s.t)
		o.eraStart = maxTime(o.eraStart, s.t)
	case evOutage:
		if s.open {
			b.SetOutage(true, time.Time{})
		} else {
			b.SetOutage(false, s.t)
			o.outageEnd = maxTime(o.outageEnd, s.t)
		}
		o.outageOpen = s.open
	}
}

// firstDecisionMismatch delivers evs in order, sel having been the
// selection since since, and returns the index after which the book's
// decisions first differ from the oracle's, or -1.
func firstDecisionMismatch(evs []schedEvent, since time.Time) (int, decisions, decisions) {
	b, o := NewBook(rules), &eventOracle{r: rules, since: since}
	for i, s := range evs {
		deliver(b, o, s)
		// Asked later too, as what is fresh goes stale.
		for _, d := range decideAfter {
			got, want := bookDecisions(b, since, s.deliver.Add(d)), oracleDecisions(o, s.deliver.Add(d))
			if got != want {
				return i, got, want
			}
		}
	}
	return -1, decisions{}, decisions{}
}

var decideAfter = []time.Duration{0, 5 * time.Second, 9 * time.Second}

// sinceFrom returns a selection's start for a schedule: zero for an even x,
// so every outcome counts, else a time in its first 40s.
func sinceFrom(x uint64) time.Time {
	if x%2 == 0 {
		return time.Time{}
	}
	return at(time.Duration(x/2%40) * time.Second)
}

// minimize drops events from evs, one at a time, while the mismatch stays.
func minimize(evs []schedEvent, since time.Time) []schedEvent {
	for changed := true; changed; {
		changed = false
		for i := 0; i < len(evs); i++ {
			cand := slices.Delete(slices.Clone(evs), i, i+1)
			if k, _, _ := firstDecisionMismatch(cand, since); k >= 0 {
				evs, changed = cand, true
				i--
			}
		}
	}
	return evs
}

// The Book makes the decisions the rules make, judged in event-time order,
// for outcomes reported up to Lateness late around switches and departures.
func TestBookDecisionsMatchEventOracle(t *testing.T) {
	s := func(d time.Duration) time.Time { return at(d * time.Second) }
	ev := func(m Owner, o Outcome, started, waiting, seen, dest, conn uint64, delivered time.Duration) schedEvent {
		return schedEvent{kind: evOutcome, e: Event{Member: m, Net: UDP, Outcome: o, Started: s(time.Duration(started)),
			Waiting: s(time.Duration(waiting)), At: s(time.Duration(seen)), Dest: dest, Conn: conn}, deliver: s(delivered)}
	}
	trial := func(e schedEvent) schedEvent {
		e.kind, e.e.TrialFor = evTrial, sel
		return e
	}
	sw := func(from Owner, t time.Duration) schedEvent {
		return schedEvent{kind: evSwitch, owner: from, net: UDP, t: s(t), deliver: s(t)}
	}
	depart := func(t time.Duration) schedEvent {
		return schedEvent{kind: evDepart, owner: sel, net: UDP, t: s(t), deliver: s(t)}
	}
	// The first two the fuzz found: an answer through the member the
	// selection moved from, seen before the switch and reported after it.
	// The rest are written by hand.
	for _, evs := range [][]schedEvent{
		{sw(other[1], 35), ev(other[1], Answered, 30, 30, 34, 1, 0, 36), ev(sel, Unanswered, 38, 40, 45, 1, 0, 45),
			trial(ev(other[1], Answered, 44, 44, 48, 0, 0, 48))},
		{sw(other[0], 7), ev(other[0], Answered, 2, 3, 6, 1, 1, 7), ev(sel, Failed, 24, 24, 26, 1, 0, 28),
			ev(sel, Unanswered, 28, 29, 34, 1, 1, 34)},
		// sel is held on 1 from 8s; b's trial answers 1 at 8s and sel answers
		// 1 at 9s, ending the hold, each reported before the other.
		{ev(sel, Answered, 0, 0, 1, 1, 0, 1), ev(sel, Unanswered, 3, 3, 5, 1, 1, 5), ev(sel, Unanswered, 6, 6, 8, 1, 2, 8),
			trial(ev(other[0], Answered, 7, 7, 8, 1, 0, 8)), ev(sel, Answered, 8, 8, 9, 1, 0, 9)},
		{ev(sel, Answered, 0, 0, 1, 1, 0, 1), ev(sel, Unanswered, 3, 3, 5, 1, 1, 5), ev(sel, Unanswered, 6, 6, 8, 1, 2, 8),
			ev(sel, Answered, 8, 8, 9, 1, 0, 9), trial(ev(other[0], Answered, 7, 7, 8, 1, 0, 11))},
		// Six releases with no answer between: the hold-off stops growing
		// at 8 times.
		{depart(1), depart(2), depart(3), depart(4), depart(5), depart(6)},
	} {
		if k, got, want := firstDecisionMismatch(evs, time.Time{}); k >= 0 {
			t.Errorf("decisions differ after %v\nbook   %+v\noracle %+v", evs[:k+1], got, want)
		}
	}
	r := rand.New(rand.NewPCG(11, 11))
	for i := range 6000 {
		var evs []schedEvent
		if i%2 == 0 {
			evs = randomDelayedSchedule(r, 30, 60)
		} else {
			evs = randomHeldSchedule(r)
		}
		since := sinceFrom(r.Uint64())
		if k, got, want := firstDecisionMismatch(evs, since); k >= 0 {
			min := minimize(evs[:k+1], since)
			_, got, want = firstDecisionMismatch(min, since)
			t.Fatalf("decisions differ after %v since %v\nbook   %+v\noracle %+v", min, since.Sub(t0), got, want)
		}
	}
}

// FuzzBookDecisionsMatchEventOracle is TestBookDecisionsMatchEventOracle on
// fuzzed schedules: an even s1 schedules a hold, and an odd s2 starts the
// selection within the schedule.
func FuzzBookDecisionsMatchEventOracle(f *testing.F) {
	f.Add(uint64(1), uint64(2))
	f.Add(uint64(2), uint64(2))
	f.Add(uint64(2), uint64(21))
	f.Fuzz(func(t *testing.T, s1, s2 uint64) {
		r := rand.New(rand.NewPCG(s1, s2))
		var evs []schedEvent
		if s1%2 == 0 {
			evs = randomHeldSchedule(r)
		} else {
			evs = randomDelayedSchedule(r, 40, 80)
		}
		since := sinceFrom(s2)
		if k, _, _ := firstDecisionMismatch(evs, since); k >= 0 {
			min := minimize(evs[:k+1], since)
			_, got, want := firstDecisionMismatch(min, since)
			require.Equal(t, want, got, "decisions differ after %v since %v", min, since.Sub(t0))
		}
	})
}
