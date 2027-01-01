// Package ledger judges a group's members by the outcomes of their users'
// traffic: when a member's failures add up to a release, and when a trial's
// answer moves a selection off a member that stopped answering.
//
// Outcomes are reported late and out of order, but never later than
// Rules.Lateness after the I/O saw them; a report later than that is dropped.
// Within that bound, every verdict is a function of the outcomes reported and
// the time it is asked for, whatever order they were reported in: outcomes
// are applied in one canonical order, and a late one is put in its place. The
// exception is a timeout and the late answer sharing its TimeoutID, which must
// be reported in that order.
// Only the last stretch of outcomes, which a late report can still land
// among, is kept; everything older is folded into the run it left behind.
package ledger

import (
	"cmp"
	"slices"
	"strings"
	"time"
)

// Net is the network an attempt was made on. A member's UDP relay can fail
// while its TCP path works, and the reverse, so each is judged on its own.
type Net uint8

const (
	TCP Net = iota
	UDP
)

// Owner is a member as it was when an attempt was made through it: a member
// removed and added again under its tag is another owner.
type Owner struct {
	Tag        string
	Membership uint64
}

// Outcome is how an attempt ended.
type Outcome uint8

const (
	// Answered is an attempt that got a response.
	Answered Outcome = iota
	// Failed is an attempt the member failed: a reset, a failed setup, a
	// stall.
	Failed
	// Unanswered is an attempt that waited for a response that never came,
	// which an app giving up looks like as well.
	Unanswered
)

// Event is the outcome of one attempt through a member: a user conn, or one
// exchange on a UDP handle.
type Event struct {
	Member  Owner
	Net     Net
	Outcome Outcome
	// Started is when the attempt began. Waiting is when it began waiting
	// for the response that never came, or zero for Started. At is when the
	// I/O saw the outcome.
	Started, Waiting, At time.Time
	// Dest identifies the attempt's destination, or is zero if unknown.
	Dest uint64
	// TrialFor is the selection a trial outcome was made for.
	TrialFor Owner
	// Conn identifies the UDP handle the outcome came on, or is zero if
	// unknown.
	Conn uint64
	// TimeoutID pairs a TCP first-response timeout with its own late answer,
	// which must be recorded after it.
	TimeoutID uint64
	// Silent marks a TCP failure that got no response from a destination
	// that hadn't answered through the member before Started: any attempt
	// begun after it began waiting that answered voids it.
	Silent bool
}

// isTrial is 1 for a trial outcome, recorded for TrialFor, and 0 otherwise.
func isTrial(e Event) int {
	if e.TrialFor != (Owner{}) {
		return 1
	}
	return 0
}

func (e Event) waiting() time.Time {
	if e.Waiting.IsZero() {
		return e.Started
	}
	return e.Waiting
}

// compareEvents is the canonical order: by when the I/O saw them, then by
// every other field, so events that compare equal are interchangeable. Which
// of two outcomes seen at the very same time came first can't be known, so a
// fixed rule decides: the one whose attempt began later goes first, and of
// two begun together, a failure or miss before a trial outcome, as a miss is
// what makes a trial due.
func compareEvents(a, b Event) int {
	return cmp.Or(
		a.At.Compare(b.At),
		b.Started.Compare(a.Started),
		cmp.Compare(isTrial(a), isTrial(b)),
		cmp.Compare(a.Outcome, b.Outcome),
		a.Waiting.Compare(b.Waiting),
		cmp.Compare(a.Dest, b.Dest),
		strings.Compare(a.Member.Tag, b.Member.Tag),
		cmp.Compare(a.Member.Membership, b.Member.Membership),
		strings.Compare(a.TrialFor.Tag, b.TrialFor.Tag),
		cmp.Compare(a.TrialFor.Membership, b.TrialFor.Membership),
		cmp.Compare(a.Conn, b.Conn),
		cmp.Compare(a.TimeoutID, b.TimeoutID),
		cmp.Compare(boolInt(a.Silent), boolInt(b.Silent)),
	)
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// Rules are the thresholds verdicts apply.
type Rules struct {
	// Limit is how many consecutive failures release a member.
	Limit int
	// Window is how long a failure keeps its streak alive.
	Window time.Duration
	// UDPRetryWindow bounds the gap between the starts of consecutive
	// failed UDP exchanges in one streak.
	UDPRetryWindow time.Duration
	// Fresh is how long a miss or a trial's answer stays evidence for a
	// trial.
	Fresh time.Duration
	// Lateness is how long after the I/O saw it an outcome may still be
	// reported; a later report is dropped.
	Lateness time.Duration
	// HoldOff is how long a member's first departure on a network, with no
	// answer since, holds it off there (HoldOffUntil); each further
	// departure with no answer between doubles it, up to 8 times.
	HoldOff time.Duration
}

// horizon is how far back failures and misses are kept apart for streaks:
// older ones can't be joined by a late report. What voids folded ones is
// taken as voiding them all, which is exact but for a TCP answer to an
// attempt begun more than the horizon before it.
func (r Rules) horizon() time.Duration {
	return r.Lateness + r.Window
}

// maxEvents bounds the failures and misses kept apart per member and network
// for streaks. Past it, the oldest seen more than Lateness ago are folded
// early, and an answer to an attempt begun among them is taken to void them
// all; only a member failing this often within the horizon without answering
// can see that.
const maxEvents = 1024

// maxMisses bounds the misses kept per member and network for trials, and
// separately those to destinations not yet known, the oldest of each going
// first: only a selection missing this often without answering loses its
// oldest.
const maxMisses = 256

// maxTrials bounds the trial answers, and separately the failed trial
// outcomes, kept per selection and network, the oldest of each going first:
// failed ones set the trials' backoff, which saturates long before.
const maxTrials = 64

// maxDestinations bounds the destinations remembered per member and network,
// the one answered longest ago going first.
const maxDestinations = 64

// Book holds the evidence on a group's members. The zero value is not
// usable; use NewBook. It is not safe for concurrent use.
type Book struct {
	rules      Rules
	eraStart   time.Time
	outageOpen bool
	outageEnd  time.Time
	logs       map[Owner]*Member
	// ver changes whenever anything a verdict reads does.
	ver uint64
	// late counts reports dropped for coming later than Lateness.
	late uint64
	// now is the latest time a report or call was made at.
	now time.Time
}

// Member is what a Book holds on one owner. A caller may keep it to skip
// looking the owner up; it stays the owner's until Forget drops its tag.
type Member struct {
	nets [2]netLog
}

type netLog struct {
	// answerAt is when the latest answer came, and answerStarted the latest
	// effective start of an attempt that got one.
	answerAt, answerStarted time.Time
	absolvedBefore          time.Time
	// dests holds the destinations that answered through the member, nil
	// until one did or a member took over from it.
	dests     *destinations
	inherited []inheritance
	// departures holds the latest times the member was released as the
	// selection for failing, up to maxDepartures, oldest first.
	departures []time.Time
	// events holds the failures and misses seen since folded that neither an
	// answer nor an outage voids, in canonical order. run is the streak over
	// what was folded: every such outcome seen before folded. cur is the
	// streak over both, valid while curOK. foldedFailedFrom is the earliest
	// voidedAfter of a folded TCP failure, and foldedOther whether any
	// other outcome was folded, since run last started empty.
	events           []Event
	foldedFailedFrom time.Time
	foldedOther      bool
	// misses holds every failure and miss no answer voids, for trials: a
	// pending move kept alive by trial answers can reach back past any
	// horizon.
	misses []Event
	// pending holds the UDP misses to destinations not known as of their
	// start, until an earlier reply reported late makes one known, which
	// moves it to misses, or Lateness passes, which settles that it never
	// counts. Kept apart, they can't push out misses that count.
	pending    []Event
	folded     time.Time
	run, cur   run
	curOK      bool
	trials     []Event
	trialCache trialCache
}

type answeredDest struct{ first, last time.Time }

// destinations holds the destinations that answered through a member on a
// network. A member that took over from it shares them, and nothing else of
// its log, so a reply reported after the switch, or an eviction, shows there
// too.
type destinations struct{ seen map[uint64]answeredDest }

// get returns when dest answered through d's member; d may be nil.
func (d *destinations) get(dest uint64) (answeredDest, bool) {
	if d == nil {
		return answeredDest{}, false
	}
	a, ok := d.seen[dest]
	return a, ok
}

// destinations returns l.dests, allocating it if l has none yet.
func (l *netLog) destinations() *destinations {
	if l.dests == nil {
		l.dests = &destinations{seen: make(map[uint64]answeredDest)}
	}
	return l.dests
}

// inheritance is a member taking over a selection at at from the member whose
// destinations src is: those that had answered by at are known for attempts
// begun since, until the next one. src is read when asked, so a reply seen by
// at but reported after counts.
type inheritance struct {
	at  time.Time
	src *destinations
}

type run struct {
	count       int
	first, last Event
	limitAt     time.Time
	// reached is when the latest run since the last expiry reached the
	// limit.
	reached time.Time
	mixed   bool
	dest    uint64
}

func (r *run) startAt(e Event) {
	r.count, r.first, r.limitAt = 1, e, time.Time{}
	r.dest, r.mixed = e.Dest, e.Outcome != Unanswered || e.Dest == 0
}

// trialCache is a Trial verdict for since, asked between from and until with
// nothing changed since (ver).
type trialCache struct {
	ok                 bool
	ver                uint64
	since, from, until time.Time
	trial              Trial
}

// NewBook returns an empty book judging by r.
func NewBook(r Rules) *Book {
	return &Book{rules: r, logs: make(map[Owner]*Member)}
}

func (b *Book) log(m Owner, n Net) *netLog {
	l := b.logs[m]
	if l == nil {
		return nil
	}
	return &l.nets[n]
}

func (b *Book) logFor(m Owner, n Net) *netLog {
	return &b.Member(m).nets[n]
}

// Member returns what b holds on m, adding an empty entry, kept until Forget
// drops m's tag, if it holds nothing yet.
func (b *Book) Member(m Owner) *Member {
	l := b.logs[m]
	if l == nil {
		l = new(Member)
		b.logs[m] = l
	}
	return l
}

// isLate reports whether a report of something the I/O saw at at comes too
// late at now.
func (b *Book) isLate(at, now time.Time) bool {
	b.now = maxTime(b.now, now)
	if now.Sub(at) > b.rules.Lateness {
		b.late++
		return true
	}
	return false
}

// Record adds e, reported at now, to its member's evidence. A failure or
// miss of an attempt started before the current era is dropped; an answer
// always shows the member served.
func (b *Book) Record(e Event, now time.Time) {
	b.RecordFor(b.Member(e.Member), e, now)
}

// RecordFor is Record for e of m's owner, m being a Member b returned.
func (b *Book) RecordFor(m *Member, e Event, now time.Time) {
	if b.isLate(e.At, now) || e.Outcome != Answered && !b.InEra(e.Started) {
		return
	}
	l := &m.nets[e.Net]
	if e.Outcome == Answered {
		b.noteAnswer(l, e)
		if len(l.events) == 0 {
			return
		}
	} else {
		if !e.At.After(l.folded) && !l.folded.IsZero() {
			// Folded early, past maxEvents.
			b.late++
			return
		}
		// What an answer voids stays void, so it is never kept: kept, it
		// could push one that still counts out of the bound.
		if l.answerVoids(e) {
			b.fold(l, e.Net, now)
			return
		}
		// One begun before an outage ended, or during one, never counts
		// toward a streak.
		if !b.outageOpen && !e.Started.Before(b.outageEnd) {
			if k := len(l.events); k == 0 || compareEvents(l.events[k-1], e) <= 0 {
				// In order: the run advances by it alone.
				l.events = append(l.events, e)
				if l.curOK {
					b.apply(&l.cur, l, e.Net, e)
				}
			} else {
				l.events = insertSorted(l.events, e)
				l.curOK = false
			}
		}
		if e.Net == UDP && e.Outcome == Unanswered && !l.known(e.Dest, e.Started) {
			l.pending = boundMisses(insertSorted(l.pending, e))
		} else {
			l.misses = boundMisses(insertSorted(l.misses, e))
		}
		b.ver++
	}
	b.fold(l, e.Net, now)
}

// RecordTrial adds e, the outcome of an attempt through e.Member made as a
// trial for e.TrialFor and reported at now, to the evidence on e.TrialFor as
// a selection. A trial's outcome counts against its own member only once
// Record adds it.
func (b *Book) RecordTrial(e Event, now time.Time) {
	if b.isLate(e.At, now) || !b.InEra(e.Started) {
		return
	}
	l := b.logFor(e.TrialFor, e.Net)
	if l.answerAt.After(e.At) {
		return
	}
	l.trials = insertTrial(l.trials, e)
	b.ver++
}

// boundMisses drops the oldest of misses past maxMisses.
func boundMisses(misses []Event) []Event {
	if over := len(misses) - maxMisses; over > 0 {
		return slices.Delete(misses, 0, over)
	}
	return misses
}

// insertTrial adds e to a bounded history, whose answers and failures have separate caps.
func insertTrial(trials []Event, e Event) []Event {
	trials = insertSorted(trials, e)
	if len(trials) <= maxTrials {
		return trials
	}
	answered := e.Outcome == Answered
	count := 0
	for i, trial := range slices.Backward(trials) {
		if (trial.Outcome == Answered) != answered {
			continue
		}
		count++
		if count > maxTrials {
			return slices.Delete(trials, i, i+1)
		}
	}
	return trials
}

func insertSorted(events []Event, e Event) []Event {
	i, _ := slices.BinarySearchFunc(events, e, compareEvents)
	return slices.Insert(events, i, e)
}

// noteAnswer records e, an answer, in l. Any answer is seen after every
// folded outcome began, by Lateness, so it voids every folded miss and UDP
// failure; a folded TCP failure it voids if its attempt began after the
// failure's voidedAfter. When it voids only part of the folded run, the run is
// taken as void whole.
func (b *Book) noteAnswer(l *netLog, e Event) {
	l.answerAt = maxTime(l.answerAt, e.At)
	l.answerStarted = maxTime(l.answerStarted, e.Started)
	if l.foldedOther || !l.foldedFailedFrom.IsZero() && l.answerStarted.After(l.foldedFailedFrom) {
		l.clearRun()
	}
	voids := func(f Event) bool {
		return e.TimeoutID != 0 && e.TimeoutID == f.TimeoutID || l.answerVoids(f)
	}
	l.events = slices.DeleteFunc(l.events, voids)
	l.misses = slices.DeleteFunc(l.misses, voids)
	l.pending = slices.DeleteFunc(l.pending, l.answerVoids)
	l.trials = slices.DeleteFunc(l.trials, func(t Event) bool { return l.answerAt.After(t.At) })
	// Only UDP misses wait on a destination becoming known, and only UDP
	// passes destinations on.
	if e.Dest != 0 && noteDest(l.destinations(), e) && e.Net == UDP {
		promote(l)
		// A member that took over from this one knows what answered here by
		// then, even if reported after it took over, and stops knowing what
		// is forgotten here.
		for _, m := range b.logs {
			if heir := &m.nets[e.Net]; heir != l && heir.inherits(l.dests) {
				promote(heir)
				heir.curOK = false
			}
		}
	}
	// A destination becoming known, or forgotten, changes which misses
	// count; with no event left, the streak is what was folded.
	l.cur, l.curOK = l.run, len(l.events) == 0
	b.ver++
}

// noteDest notes in ds that e's destination answered, and reports whether
// that changed which destinations ds knows as of when: one known earlier than
// before, or one forgotten, the one answered longest ago, past
// maxDestinations.
func noteDest(ds *destinations, e Event) bool {
	d, ok := ds.seen[e.Dest]
	if !ok && len(ds.seen) >= maxDestinations {
		var oldest uint64
		var oldestAt time.Time
		found := false
		for k, v := range ds.seen {
			if !found || v.last.Before(oldestAt) || v.last.Equal(oldestAt) && k < oldest {
				oldest, oldestAt, found = k, v.last, true
			}
		}
		// A reply older than every one remembered is the one left out.
		if e.At.Before(oldestAt) || e.At.Equal(oldestAt) && e.Dest < oldest {
			return false
		}
		delete(ds.seen, oldest)
	}
	// Past the limit, ok is false: one was forgotten.
	changed := !ok || e.At.Before(d.first)
	if changed {
		d.first = e.At
	}
	d.last = maxTime(d.last, e.At)
	ds.seen[e.Dest] = d
	return changed
}

// promote moves l's pending misses whose destination is now known to the
// misses that count.
func promote(l *netLog) {
	l.pending = slices.DeleteFunc(l.pending, func(p Event) bool {
		if !l.known(p.Dest, p.Started) {
			return false
		}
		l.misses = boundMisses(insertSorted(l.misses, p))
		return true
	})
}

func (l *netLog) inherits(src *destinations) bool {
	return slices.ContainsFunc(l.inherited, func(in inheritance) bool { return in.src == src })
}

// fold folds the failures and misses seen more than the horizon before now,
// or past maxEvents the oldest, into l's run.
func (b *Book) fold(l *netLog, n Net, now time.Time) {
	cutoff, settled := now.Add(-b.rules.horizon()), now.Add(-b.rules.Lateness)
	// A UDP miss to a destination still unknown once no earlier reply can
	// be reported never counts toward anything.
	if n == UDP {
		dead := func(e Event) bool {
			return e.Outcome == Unanswered && e.At.Before(settled) && !l.known(e.Dest, e.Started)
		}
		l.misses = slices.DeleteFunc(l.misses, dead)
		l.pending = slices.DeleteFunc(l.pending, dead)
		if len(l.events) > 0 && slices.ContainsFunc(l.events, dead) {
			l.events = slices.DeleteFunc(l.events, dead)
			l.curOK = false
		}
	}
	k := 0
	for k < len(l.events) && (l.events[k].At.Before(cutoff) || len(l.events)-k > maxEvents && l.events[k].At.Before(settled)) {
		e := l.events[k]
		l.folded = maxTime(l.folded, e.At)
		k++
		// One that doesn't count now never will, as what voids it only
		// grows, so nothing that voids it voids the run.
		if !b.streakAdmitted(l, n, e) {
			continue
		}
		b.apply(&l.run, l, n, e)
		if e.Net == TCP && e.Outcome == Failed {
			if from := voidedAfter(e); l.foldedFailedFrom.IsZero() || from.Before(l.foldedFailedFrom) {
				l.foldedFailedFrom = from
			}
		} else {
			l.foldedOther = true
		}
	}
	if k > 0 {
		l.events = slices.Delete(l.events, 0, k)
	}
}

// clearRun empties l's folded run.
func (l *netLog) clearRun() {
	l.run, l.foldedFailedFrom, l.foldedOther, l.curOK = run{}, time.Time{}, false, false
}

// floor returns t, or the horizon before the latest report if that is later:
// a bound that cuts into what was folded is taken to cut it whole.
func (b *Book) floor(t time.Time) time.Time {
	if b.now.IsZero() {
		return t
	}
	return maxTime(t, b.now.Add(-b.rules.horizon()))
}

// NewEra starts a new era at at, as on a pause or a network change: no
// attempt started before it counts any more.
func (b *Book) NewEra(at time.Time) {
	at = b.floor(at)
	if !at.After(b.eraStart) {
		return
	}
	b.eraStart = at
	for _, l := range b.logs {
		for n := range l.nets {
			nl := &l.nets[n]
			nl.clearRun()
			nl.events = slices.DeleteFunc(nl.events, func(e Event) bool { return !b.InEra(e.Started) })
			nl.misses = slices.DeleteFunc(nl.misses, func(e Event) bool { return !b.InEra(e.Started) })
			nl.pending = slices.DeleteFunc(nl.pending, func(e Event) bool { return !b.InEra(e.Started) })
			nl.trials = slices.DeleteFunc(nl.trials, func(e Event) bool { return !b.InEra(e.Started) })
			nl.curOK = false
		}
	}
	b.ver++
}

// SetOutage records whether an outage of the device's own network is
// suspected, and when the latest suspected one ended. A failure of an attempt
// started while one was suspected, or before the latest ended, says more
// about the outage than about its member, so it doesn't count toward a
// streak; it still counts toward a trial. A failed trial begun before the
// latest ended holds back no trial after it (Trial.Failures).
func (b *Book) SetOutage(open bool, lastEnd time.Time) {
	closing := b.outageOpen && !open
	if !closing && open == b.outageOpen && !lastEnd.After(b.outageEnd) {
		return
	}
	switch {
	case closing:
		// An outage ends after every report made during it.
		lastEnd = maxTime(lastEnd, b.now)
	case !open:
		lastEnd = b.floor(lastEnd)
	}
	b.outageOpen = open
	b.outageEnd = maxTime(b.outageEnd, lastEnd)
	// Every folded failure began before the floor, so it began during the
	// outage or before it ended.
	for _, l := range b.logs {
		for n := range l.nets {
			nl := &l.nets[n]
			nl.clearRun()
			nl.events = slices.DeleteFunc(nl.events, func(e Event) bool { return open || e.Started.Before(b.outageEnd) })
		}
	}
	b.ver++
}

// Absolve uncounts m's failures on n seen before before, as when a probe
// that passed since shows m serving, and, at now, every failure folded
// already.
func (b *Book) Absolve(m Owner, n Net, before, now time.Time) {
	l := b.logFor(m, n)
	b.now = maxTime(b.now, now)
	before = b.floor(before)
	if !before.After(l.absolvedBefore) {
		return
	}
	l.absolvedBefore = before
	l.clearRun()
	b.ver++
}

// Forget drops what the book holds on every owner of tag, trials made
// through it included; a member that took over from one keeps what it
// inherited.
func (b *Book) Forget(tag string) {
	for m, l := range b.logs {
		if m.Tag == tag {
			delete(b.logs, m)
			continue
		}
		for n := range l.nets {
			l.nets[n].trials = slices.DeleteFunc(l.nets[n].trials, func(e Event) bool { return e.Member.Tag == tag })
		}
	}
	b.ver++
}

// Switch records that n's selection moved from from to to at at; released
// means from was released for failing, which leaves it Departed on n.
//
// On UDP, to treats the destinations that had answered through from by at,
// even if reported after, as its own for attempts begun from at on, as a UDP
// miss counts only to a known destination. They aren't passed on again.
func (b *Book) Switch(n Net, from, to Owner, at time.Time, released bool) {
	b.now = maxTime(b.now, at)
	src := b.logFor(from, n)
	if released {
		i, _ := slices.BinarySearchFunc(src.departures, at, time.Time.Compare)
		src.departures = slices.Insert(src.departures, i, at)
		if over := len(src.departures) - maxDepartures; over > 0 {
			src.departures = slices.Delete(src.departures, 0, over)
		}
	}
	if n == UDP {
		l := b.logFor(to, n)
		l.inherited = append(l.inherited, inheritance{at: at, src: src.destinations()})
		if over := len(l.inherited) - maxInheritances; over > 0 {
			l.inherited = slices.Delete(l.inherited, 0, over)
		}
	}
	b.ver++
}

// maxInheritances bounds the inheritances kept per member and network, each
// answering for attempts begun between it and the next: an attempt begun
// before the oldest kept has inherited nothing.
const maxInheritances = 8

// maxDepartures bounds the departures kept per member and network: past
// four unanswered ones the hold-off no longer grows.
const maxDepartures = 4

// Departed reports whether m is being left on n: it was released as n's
// selection for failing and hasn't answered on n since. A new era doesn't end
// a departure: only an answer shows the member serving again.
func (b *Book) Departed(m *Member, n Net) bool {
	return !b.departedAt(m, n).IsZero()
}

// departedAt returns when m was released as n's selection, if it is still
// being left as Departed has it, or zero.
func (b *Book) departedAt(m *Member, n Net) time.Time {
	l := &m.nets[n]
	if len(l.departures) == 0 {
		return time.Time{}
	}
	if last := l.departures[len(l.departures)-1]; !l.answerAt.After(last) {
		return last
	}
	return time.Time{}
}

// HoldOffUntil returns when m's departure on n stops holding it off there,
// or zero if it isn't Departed: Rules.HoldOff after its latest release,
// doubled for each earlier release since its latest answer, up to 8 times.
func (b *Book) HoldOffUntil(m *Member, n Net) time.Time {
	l := &m.nets[n]
	last := b.departedAt(m, n)
	if last.IsZero() {
		return time.Time{}
	}
	unanswered := 0
	for _, d := range l.departures {
		if !l.answerAt.After(d) {
			unanswered++
		}
	}
	return last.Add(b.rules.HoldOff << (unanswered - 1))
}

// ProbationAt returns when m's live run on n, at now, began, if m is
// Departed there, the run began at or after since, when m last became n's
// selection, and it isn't UDP misses to one destination alone
// (Streak.OneDestination, a trial's to judge); or zero.
func (b *Book) ProbationAt(m *Member, n Net, since, now time.Time) time.Time {
	if !b.Departed(m, n) {
		return time.Time{}
	}
	st := b.streak(&m.nets[n], n, now)
	if st.Count == 0 || st.FirstAt.Before(since) || n == UDP && st.OneDestination {
		return time.Time{}
	}
	return st.FirstAt
}

// LastAnswer returns when m's latest answer on n came, and the latest
// effective start of an attempt that got one; zero for none.
func (b *Book) LastAnswer(m Owner, n Net) (at, started time.Time) {
	if l := b.log(m, n); l != nil {
		return l.answerAt, l.answerStarted
	}
	return time.Time{}, time.Time{}
}

// LastDestinationAnswer returns the latest answer time for a remembered destination, or zero.
func (b *Book) LastDestinationAnswer(m Owner, n Net, dest uint64) time.Time {
	if l := b.log(m, n); l != nil {
		if d, ok := l.dests.get(dest); ok {
			return d.last
		}
	}
	return time.Time{}
}

// Known reports whether dest had answered through m on n before asOf, or, on
// UDP, through the member m took over from by the latest switch no later than
// asOf.
func (b *Book) Known(m Owner, n Net, dest uint64, asOf time.Time) bool {
	l := b.log(m, n)
	return l != nil && l.known(dest, asOf)
}

func (l *netLog) known(dest uint64, asOf time.Time) bool {
	if dest == 0 {
		return false
	}
	for i := len(l.inherited) - 1; i >= 0; i-- {
		if in := l.inherited[i]; !in.at.After(asOf) {
			if d, ok := in.src.get(dest); ok && !d.first.After(in.at) {
				return true
			}
			break
		}
	}
	d, ok := l.dests.get(dest)
	return ok && d.first.Before(asOf)
}

// InEra reports whether an attempt begun at started began in the current era
// (NewEra).
func (b *Book) InEra(started time.Time) bool { return !started.Before(b.eraStart) }

// answerVoids reports whether an answer l holds shows its member served
// after e, one of its events, failed: for an attempt left unanswered, any
// answer since it began waiting; for a TCP failure, an attempt begun after
// its voidedAfter that answered, as a path can keep established flows alive
// while failing every new one; for a UDP failure, any answer since.
func (l *netLog) answerVoids(e Event) bool {
	switch {
	case e.Outcome == Unanswered:
		return l.answerAt.After(e.waiting())
	case e.Net == TCP:
		return l.answerStarted.After(voidedAfter(e))
	default:
		return l.answerAt.After(e.At)
	}
}

// voidedAfter returns when an attempt that answered must have begun after to
// void e, a TCP failure: when e was seen, or, for a Silent one, when it
// began waiting.
func voidedAfter(e Event) time.Time {
	if e.Silent {
		return e.waiting()
	}
	return e.At
}

// streakAdmitted reports whether e, one of l's events on n, counts toward a
// streak.
func (b *Book) streakAdmitted(l *netLog, n Net, e Event) bool {
	if b.outageOpen || e.Started.Before(b.outageEnd) || e.At.Before(l.absolvedBefore) || l.answerVoids(e) {
		return false
	}
	// A UDP destination that never answers looks the same as a dead relay.
	return n != UDP || e.Outcome != Unanswered || l.known(e.Dest, e.Started)
}

// missAdmitted reports whether e, one of l's events on n, is a miss counted
// toward a trial for l's member as a selection since since: an attempt left
// unanswered, or one the member failed, as when the far end resets every
// conn, which only a trial tells from a captive portal doing the same.
func (b *Book) missAdmitted(l *netLog, n Net, e Event, since time.Time) bool {
	return !e.At.Before(since) && !l.answerVoids(e) &&
		(n != UDP || e.Outcome == Failed || l.known(e.Dest, e.Started))
}

// trialAdmitted reports whether e, a trial outcome for l's member as n's
// selection, counts since since: one from before the selection last answered
// is over, and one left unanswered is obsolete once its member answered.
func (b *Book) trialAdmitted(l *netLog, n Net, e Event, since time.Time) bool {
	if e.At.Before(since) || l.answerAt.After(e.At) {
		return false
	}
	if e.Outcome == Unanswered {
		if own := b.log(e.Member, n); own != nil && own.answerAt.After(e.waiting()) {
			return false
		}
	}
	return true
}

// Streak is a member's live run of consecutive failures on a network.
type Streak struct {
	// Count is how many failures in a row the run holds, zero if none is
	// live.
	Count int
	// FirstAt is when the run's first failure came, and FirstStarted when
	// its attempt began; LastAt is when its latest came.
	FirstAt, FirstStarted, LastAt time.Time
	// LimitAt is when the run reached the limit, or zero if it hasn't.
	LimitAt time.Time
	// FailedSinceAnswer is set while a run since the member last answered
	// reached the limit, though a later failure may have started it over:
	// a member whose run ran out on an attempt begun too long after the one
	// before it still hasn't served.
	FailedSinceAnswer bool
	// OneDestination requires every failure, including parallel attempts,
	// to be an unanswered request with the same nonzero destination key.
	OneDestination bool
	Dest           uint64
}

// StreakOf returns the run of consecutive failures on n live at now of m's
// owner, m being a Member b returned.
//
// Two counted failures, in canonical order, are consecutive when the later
// one's attempt began after the earlier one was seen: a failure on an older
// attempt is part of the same event. For UDP the later one must also begin
// within UDPRetryWindow of the earlier one's start, unless both are misses on
// different handles. A run ends once Window passes without a failure. On
// TCP, consecutive misses on one destination that had never answered through
// m count once while m answered within Window: an app retrying one dead host
// says nothing about the member.
func (b *Book) StreakOf(m *Member, n Net, now time.Time) Streak {
	return b.streak(&m.nets[n], n, now)
}

func (b *Book) streak(l *netLog, n Net, now time.Time) Streak {
	if l.curOK && l.cur.count == 0 {
		return Streak{}
	}
	if !l.curOK {
		l.cur = l.run
		for _, e := range l.events {
			b.apply(&l.cur, l, n, e)
		}
		l.curOK = true
	}
	r := l.cur
	if r.count == 0 || !AgeWithin(now, r.last.At, b.rules.Window) {
		return Streak{}
	}
	return Streak{
		Count:             r.count,
		FirstAt:           r.first.At,
		FirstStarted:      r.first.Started,
		LastAt:            r.last.At,
		LimitAt:           r.limitAt,
		FailedSinceAnswer: !r.reached.IsZero() && !l.answerAt.After(r.reached),
		OneDestination:    !r.mixed,
		Dest:              r.dest,
	}
}

// apply advances r, a run on n through l's member, by e, the next event in
// canonical order.
func (b *Book) apply(r *run, l *netLog, n Net, e Event) {
	if !b.streakAdmitted(l, n, e) {
		return
	}
	if r.count > 0 && !AgeWithin(e.At, r.last.At, b.rules.Window) {
		*r = run{}
	}
	// Uncounted ones too: parallel sessions to two destinations going
	// silent at once aren't one destination's.
	if r.count > 0 && (e.Outcome != Unanswered || e.Dest != r.dest) {
		r.mixed = true
	}
	switch {
	case r.count == 0:
		r.startAt(e)
	case n == TCP && b.repeatsSilentDestination(l, r.last, e):
		return
	case !e.Started.After(r.last.At):
		return
	case n == UDP && e.Started.Sub(r.last.Started) > b.rules.UDPRetryWindow && !retriesOnNewHandle(r.last, e):
		r.startAt(e)
	default:
		r.count++
	}
	r.last = e
	if r.count == b.rules.Limit {
		r.limitAt, r.reached = e.At, e.At
	}
}

// isMiss reports whether e went unanswered: left so, or a Silent failure.
func isMiss(e Event) bool {
	return e.Outcome == Unanswered || e.Silent
}

// retriesOnNewHandle reports whether e and last, UDP misses, came on two
// known handles: an app that sets up a new session is retrying, and only a
// one-way keepalive repeats on one handle.
func retriesOnNewHandle(last, e Event) bool {
	return e.Outcome == Unanswered && last.Outcome == Unanswered && e.Conn != 0 && last.Conn != 0 && e.Conn != last.Conn
}

// repeatsSilentDestination reports whether e, a TCP miss, repeats last, the
// run's latest counted failure, on a destination that had answered through
// the member before neither attempt, while the member answered within Window.
// A member that answered nothing lately gets no such benefit of the doubt.
func (b *Book) repeatsSilentDestination(l *netLog, last, e Event) bool {
	return isMiss(e) && isMiss(last) && e.Dest != 0 && e.Dest == last.Dest &&
		!l.known(e.Dest, e.Started) && !l.known(last.Dest, last.Started) &&
		!l.answerAt.IsZero() && e.At.Sub(l.answerAt) < b.rules.Window
}

// Trial is what the evidence says of trials for a selection.
type Trial struct {
	// Fresh is set while a miss of the selection's left unanswered came
	// within Fresh, or a failure with Limit fresh misses did: a trial may be
	// due.
	Fresh bool
	// Misses is how many counted misses of the selection's are fresh, up to
	// Limit.
	Misses int
	// Failed is set when a trial failed since the selection last answered,
	// however long ago it began: an answer is then only pending.
	Failed bool
	// failedDests holds the destinations of the trials failed since the
	// selection last answered and begun since the latest outage ended
	// (SetOutage), zero where unknown.
	failedDests []uint64
	// Move is the member whose trial answer moved the selection to it
	// within Fresh, or "" for none, and MoveAt when the outcome that
	// completed that move was seen: the answer, or the miss that completed
	// a pending one.
	Move   string
	MoveAt time.Time
	// Pending is the member a further miss of the selection's would move it
	// to, or "" for none.
	Pending string
}

// Failures returns how many trials begun since the latest outage ended
// failed since the selection last answered; they space further trials.
func (t Trial) Failures() int { return len(t.failedDests) }

// FailuresTo returns how many of Failures went to dest, counting those that
// failed before naming a destination.
func (t Trial) FailuresTo(dest uint64) int {
	n := 0
	for _, d := range t.failedDests {
		if d == dest || d == 0 {
			n++
		}
	}
	return n
}

// TrialOf returns, at now, what the evidence on the selection tagged selTag,
// whose Member m is, as n's selection since since says of trials made for
// it, it having stood since since.
//
// A trial's answer moves the selection at once while at least Limit counted
// misses of sel's, attempts it left unanswered or failed, are fresh and no
// trial has failed since sel last answered; an attempt left unanswered by a
// destination that had answered through sel counts as Limit, and consecutive
// misses on one that never had count once. Otherwise the answer is pending
// for Fresh, and a counted miss of sel's on an attempt begun since completes
// the move, as does a repeat on a destination the pending member answered.
// While the fresh counted misses name one destination and no other, only an
// answer to it moves sel at once, and only a miss on another completes a
// pending move to a member that answered no such destination: a destination
// gone silent looks the same as a dead relay. Misses naming no
// destination are left out, so misses that name none leave the move to the
// rules above. A trial's failure drops its member's pending move.
func (b *Book) TrialOf(m *Member, selTag string, n Net, since, now time.Time) Trial {
	return b.trialOf(&m.nets[n], selTag, n, since, now)
}

func (b *Book) trialOf(l *netLog, selTag string, n Net, since, now time.Time) Trial {
	if len(l.misses) == 0 && len(l.trials) == 0 {
		return Trial{}
	}
	c := &l.trialCache
	if c.ok && c.ver == b.ver && c.since.Equal(since) && !now.Before(c.from) && !now.After(c.until) {
		return c.trial
	}
	t, until := b.trial(l, selTag, n, since, now)
	*c = trialCache{ok: true, ver: b.ver, since: since, from: now, until: until, trial: t}
	return t
}

// trial is TrialOf uncached. It also returns until when its result holds as
// now moves on, nothing else changing: the earliest a fresh time it compared
// now with goes stale.
func (b *Book) trial(l *netLog, selTag string, n Net, since, now time.Time) (Trial, time.Time) {
	until := time.Time{}
	freshNow := func(t time.Time) bool {
		ok := freshAt(now, t, b.rules.Fresh)
		if ok {
			if end := t.Add(b.rules.Fresh); until.IsZero() || end.Before(until) {
				until = end
			}
		}
		return ok
	}
	var (
		t      Trial
		misses []time.Time
		// due is the latest miss that makes a trial due: one left
		// unanswered, or a failure with Limit fresh misses, as a lone reset
		// may be the destination's.
		due, prev              Event
		hasPrev, prevKnown     bool
		pending                string
		pendingAt, pendingLast time.Time
		// missed holds the counted misses, and pendingDests the
		// destinations pending's member answered.
		missed       []Event
		pendingDests []uint64
	)
	freshMisses := func(at time.Time) int {
		k := 0
		for _, m := range misses {
			if AgeWithin(at, m, b.rules.Fresh) {
				k++
			}
		}
		return k
	}
	// answersTheMisses reports whether answering dests moves the selection
	// at at: the misses fresh at at don't name exactly one destination, or
	// one of dests is the one they name.
	answersTheMisses := func(at time.Time, dests ...uint64) bool {
		var one uint64
		// missed is in time order, so the fresh ones are its tail.
		for i := len(missed) - 1; i >= 0 && AgeWithin(at, missed[i].At, b.rules.Fresh); i-- {
			switch d := missed[i].Dest; {
			case d == 0:
			case one != 0 && d != one:
				return true
			default:
				one = d
			}
		}
		return one == 0 || slices.Contains(dests, one)
	}
	i, j := 0, 0
	// The scan goes on past the first move, which stands, so failures and
	// the counts after it cover every admitted outcome.
	for i < len(l.misses) || j < len(l.trials) {
		var e Event
		trial := j < len(l.trials) && (i == len(l.misses) || compareEvents(l.trials[j], l.misses[i]) < 0)
		if trial {
			e, j = l.trials[j], j+1
			if !b.trialAdmitted(l, n, e, since) || e.Member.Tag == selTag {
				continue
			}
		} else {
			e, i = l.misses[i], i+1
			if !b.missAdmitted(l, n, e, since) {
				continue
			}
		}
		switch {
		case !trial:
			// A UDP miss counts only to a known destination; a failure
			// counts to any, so it may repeat on one that never answered.
			destKnown := n == UDP && e.Outcome == Unanswered || l.known(e.Dest, e.Started)
			repeat := !destKnown && e.Dest != 0 && hasPrev && !prevKnown && prev.Dest == e.Dest &&
				freshAt(e.At, prev.At, b.rules.Fresh)
			prev, hasPrev, prevKnown = e, true, destKnown
			// A destination that served going silent counts as Limit misses,
			// though answersTheMisses still holds the move to it; a failure,
			// which a destination's own trouble can cause, doesn't.
			known := destKnown && e.Outcome == Unanswered
			if e.Outcome == Unanswered {
				due = e
			}
			// A repeat isn't counted, but one to a destination pending's
			// member answered shows sel's route failing, not the destination.
			if repeat && (pending == "" || !slices.Contains(pendingDests, e.Dest)) {
				continue
			}
			if !repeat {
				missed = append(missed, e)
				if known {
					misses = slices.Repeat([]time.Time{e.At}, b.rules.Limit)
				} else {
					misses = append(misses, e.At)
				}
				if len(misses) > b.rules.Limit {
					misses = misses[len(misses)-b.rules.Limit:]
				}
				if e.Outcome == Failed && freshMisses(e.At) >= b.rules.Limit {
					due = e
				}
			}
			if pending != "" && e.Started.After(pendingAt) && answersTheMisses(e.At, pendingDests...) {
				// A move older than Fresh is over, and the replay goes on.
				if t.Move == "" && freshAt(e.At, pendingLast, b.rules.Fresh) && freshNow(e.At) {
					t.Move, t.MoveAt = pending, e.At
				}
				pending = ""
			}
		case e.Outcome != Answered:
			t.Failed = true
			// One begun before the latest outage ended met the outage.
			if !e.Started.Before(b.outageEnd) {
				t.failedDests = append(t.failedDests, e.Dest)
			}
			if pending == e.Member.Tag {
				pending = ""
			}
		case due.At.IsZero() || !freshAt(e.At, due.At, b.rules.Fresh):
		case t.Failed || freshMisses(e.At) < b.rules.Limit || !answersTheMisses(e.At, e.Dest):
			// A later answer from the same member doesn't push the move
			// back, but one after it went stale is a new pending move.
			if pending != e.Member.Tag || !freshAt(e.At, pendingLast, b.rules.Fresh) {
				pending, pendingAt, pendingDests = e.Member.Tag, e.At, nil
			}
			pendingLast = e.At
			pendingDests = append(pendingDests, e.Dest)
		case t.Move == "" && freshNow(e.At):
			t.Move, t.MoveAt = e.Member.Tag, e.At
		}
	}
	t.Fresh = !due.At.IsZero() && freshNow(due.At)
	for _, m := range misses {
		if AgeWithin(now, m, b.rules.Fresh) {
			t.Misses++
			if end := m.Add(b.rules.Fresh); until.IsZero() || end.Before(until) {
				until = end
			}
		}
	}
	if pending != "" && freshNow(pendingLast) {
		t.Pending = pending
	}
	if until.IsZero() {
		until = farFuture
	} else {
		// freshAt holds through until itself; ageWithin only before it.
		until = until.Add(-1)
	}
	return t, until
}

var farFuture = time.Unix(1<<62, 0)

// trialAnswerTo returns the member of the earliest trial for the selection
// whose Member m is, on n since since, that answered dest at or after from
// and is fresh at now, or "" for none.
func (b *Book) trialAnswerTo(m *Member, selTag string, n Net, dest uint64, from, since, now time.Time) string {
	l := &m.nets[n]
	if dest == 0 {
		return ""
	}
	for _, e := range l.trials {
		if e.Outcome == Answered && e.Dest == dest && !e.At.Before(from) && e.Member.Tag != selTag &&
			b.trialAdmitted(l, n, e, since) && freshAt(now, e.At, b.rules.Fresh) {
			return e.Member.Tag
		}
	}
	return ""
}

// HeldMove returns the member a trial moves the selection whose Member m is
// to at now, on n since since, while its run is held for a trial on dest
// from limitAt: TrialOf's move if completed before limitAt, as the hold came
// after it; otherwise the earliest fresh trial that answered dest from
// limitAt; or "". byHold reports whether the hold's rule named it.
func (b *Book) HeldMove(m *Member, selTag string, n Net, dest uint64, limitAt, since, now time.Time) (member string, byHold bool) {
	if t := b.TrialOf(m, selTag, n, since, now); t.Move != "" && t.MoveAt.Before(limitAt) {
		return t.Move, false
	}
	member = b.trialAnswerTo(m, selTag, n, dest, limitAt, since, now)
	return member, member != ""
}

// freshAt reports whether t is at most fresh before now.
func freshAt(now, t time.Time, fresh time.Duration) bool {
	return now.Sub(t) <= fresh
}

// AgeWithin reports whether t is within window of now. A t after now, as
// from clock skew, counts as within.
func AgeWithin(now, t time.Time, window time.Duration) bool {
	return max(0, now.Sub(t)) < window
}

func maxTime(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}
