package ledger

import (
	"slices"
	"time"
)

// oracle is the spec the Book implements, written the plain way: it keeps
// every outcome it is given and replays them all for each verdict. It has no
// notion of lateness or of the Book's floor on bounds, so a test hands it
// only what the Book accepted, with bounds already floored, and no TCP answer
// to an attempt begun more than the horizon before it. It trims trial
// outcomes and inheritances as the Book does, those being part of the spec.
type oracle struct {
	rules      Rules
	eraStart   time.Time
	outageOpen bool
	outageEnd  time.Time
	logs       map[Owner]*[2]oracleLog
}

type oracleLog struct {
	events, trials          []Event
	answerAt, answerStarted time.Time
	absolvedBefore          time.Time
	answered                *destinations
	inherited               []oracleInheritance
}

// oracleInheritance is a member taking over a selection from from at at.
type oracleInheritance struct {
	at   time.Time
	from Owner
}

func newOracle(r Rules) *oracle {
	return &oracle{rules: r, logs: make(map[Owner]*[2]oracleLog)}
}

func (o *oracle) log(m Owner, n Net) *oracleLog {
	if l := o.logs[m]; l != nil {
		return &l[n]
	}
	return nil
}

func (o *oracle) logFor(m Owner, n Net) *oracleLog {
	l := o.logs[m]
	if l == nil {
		l = new([2]oracleLog)
		o.logs[m] = l
	}
	return &l[n]
}

func (o *oracle) inEra(e Event) bool { return !e.Started.Before(o.eraStart) }

func (o *oracle) Record(e Event) {
	if e.Outcome != Answered && !o.inEra(e) {
		return
	}
	l := o.logFor(e.Member, e.Net)
	if e.Outcome != Answered {
		l.events = insertSorted(l.events, e)
		return
	}
	l.answerAt = maxTime(l.answerAt, e.At)
	l.answerStarted = maxTime(l.answerStarted, e.Started)
	if e.Dest != 0 {
		if l.answered == nil {
			l.answered = &destinations{seen: make(map[uint64]answeredDest)}
		}
		noteDest(l.answered, e)
	}
}

func (o *oracle) RecordTrial(e Event) {
	if !o.inEra(e) {
		return
	}
	l := o.logFor(e.TrialFor, e.Net)
	l.trials = trimTrials(insertSorted(l.trials, e))
}

func (o *oracle) NewEra(at time.Time) { o.eraStart = maxTime(o.eraStart, at) }

func (o *oracle) SetOutage(open bool, lastEnd time.Time) {
	o.outageOpen = open
	o.outageEnd = maxTime(o.outageEnd, lastEnd)
}

func (o *oracle) Absolve(m Owner, n Net, before time.Time) {
	l := o.logFor(m, n)
	l.absolvedBefore = maxTime(l.absolvedBefore, before)
}

// Inherit gives to, on UDP, the destinations that had answered through from
// by now, looked up when a verdict is asked for.
func (o *oracle) Inherit(from, to Owner, n Net, now time.Time) {
	if n != UDP {
		return
	}
	l := o.logFor(to, n)
	l.inherited = append(l.inherited, oracleInheritance{at: now, from: from})
	if over := len(l.inherited) - maxInheritances; over > 0 {
		l.inherited = slices.Delete(l.inherited, 0, over)
	}
}

func (o *oracle) asNetLog(l *oracleLog, n Net) *netLog {
	nl := &netLog{answerAt: l.answerAt, answerStarted: l.answerStarted, absolvedBefore: l.absolvedBefore,
		dests: l.answered}
	for _, in := range l.inherited {
		var src *destinations
		if from := o.log(in.from, n); from != nil {
			src = from.answered
		}
		nl.inherited = append(nl.inherited, inheritance{at: in.at, src: src})
	}
	return nl
}

func (o *oracle) streakAdmitted(l *netLog, n Net, e Event) bool {
	if !o.inEra(e) || o.outageOpen || e.Started.Before(o.outageEnd) || e.At.Before(l.absolvedBefore) || l.answerVoids(e) {
		return false
	}
	return n != UDP || e.Outcome != Unanswered || l.known(e.Dest, e.Started)
}

func (o *oracle) Streak(m Owner, n Net, now time.Time) Streak {
	ol := o.log(m, n)
	if ol == nil {
		return Streak{}
	}
	l := o.asNetLog(ol, n)
	var r run
	// one is set while every admitted failure of r is a UDP miss to dest.
	var (
		one  bool
		dest uint64
	)
	start := func(e Event) {
		r.count, r.first, r.limitAt = 1, e, time.Time{}
		one, dest = n == UDP && e.Outcome == Unanswered && e.Dest != 0, e.Dest
	}
	for _, e := range ol.events {
		if !o.streakAdmitted(l, n, e) {
			continue
		}
		if r.count > 0 && !AgeWithin(e.At, r.last.At, o.rules.Window) {
			r = run{}
		}
		newHandle := e.Outcome == Unanswered && r.last.Outcome == Unanswered && e.Conn != 0 && r.last.Conn != 0 && e.Conn != r.last.Conn
		if r.count > 0 && (e.Outcome != Unanswered || e.Dest != dest) {
			one = false
		}
		switch {
		case r.count == 0:
			start(e)
		case n == TCP && o.repeatsSilentDestination(l, r.last, e):
			continue
		case !e.Started.After(r.last.At):
			continue
		case n == UDP && e.Started.Sub(r.last.Started) > o.rules.UDPRetryWindow && !newHandle:
			start(e)
		default:
			r.count++
		}
		r.last = e
		if r.count == o.rules.Limit {
			r.limitAt, r.reached = e.At, e.At
		}
	}
	if r.count == 0 || !AgeWithin(now, r.last.At, o.rules.Window) {
		return Streak{}
	}
	return Streak{Count: r.count, FirstAt: r.first.At, FirstStarted: r.first.Started, LastAt: r.last.At,
		LimitAt: r.limitAt, FailedSinceAnswer: !r.reached.IsZero() && !l.answerAt.After(r.reached),
		OneDestination: one, Dest: dest}
}

func (o *oracle) repeatsSilentDestination(l *netLog, last, e Event) bool {
	return (e.Outcome == Unanswered || e.Silent) && (last.Outcome == Unanswered || last.Silent) && e.Dest != 0 && e.Dest == last.Dest &&
		!l.known(e.Dest, e.Started) && !l.known(last.Dest, last.Started) &&
		!l.answerAt.IsZero() && e.At.Sub(l.answerAt) < o.rules.Window
}

// Trial replays every outcome for a trial verdict, as Book.trial does over
// what the Book keeps apart.
func (o *oracle) Trial(sel Owner, n Net, since, now time.Time) Trial {
	ol := o.log(sel, n)
	if ol == nil {
		return Trial{}
	}
	// The Book's trial replay is shared code; feed it every admitted outcome.
	b := &Book{rules: o.rules, eraStart: o.eraStart, outageOpen: o.outageOpen, outageEnd: o.outageEnd, logs: map[Owner]*Member{}}
	for m, ls := range o.logs {
		var mem Member
		for k := range ls {
			mem.nets[k] = *o.asNetLog(&ls[k], Net(k))
		}
		b.logs[m] = &mem
	}
	l := b.log(sel, n)
	l.misses = slices.DeleteFunc(slices.Clone(ol.events), func(e Event) bool { return !o.inEra(e) })
	l.trials = slices.DeleteFunc(slices.Clone(ol.trials), func(e Event) bool { return !o.inEra(e) })
	t, _ := b.trial(l, sel.Tag, n, since, now)
	return t
}

func (o *oracle) LastAnswer(m Owner, n Net) (time.Time, time.Time) {
	if l := o.log(m, n); l != nil {
		return l.answerAt, l.answerStarted
	}
	return time.Time{}, time.Time{}
}
