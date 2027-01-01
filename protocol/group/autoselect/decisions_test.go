package autoselect

import (
	"cmp"
	"context"
	"fmt"
	"math/rand/v2"
	"net"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/getlantern/lantern-box/protocol/group/autoselect/internal/ledger"
)

// This file drives a group with UDP reports delivered up to reportLateness
// after their I/O, in the orders goroutine scheduling can produce, and
// checks after each delivery that the group acts on what its evidence
// says: the trial move the evidence names is made, for a selection held for
// a trial (heldForTrialLocked) as for any other.

type groupReport struct {
	kind    string // reply, miss, trial
	member  string
	outcome ledger.Outcome
	dest    int
	waiting time.Duration // from the schedule's start
	at      time.Duration
	deliver time.Duration
}

func (r groupReport) String() string {
	return fmt.Sprintf("%s{%s o=%d d=%d w=%v at=%v @%v}", r.kind, r.member, r.outcome, r.dest, r.waiting, r.at, r.deliver)
}

func randomGroupSchedule(r *rand.Rand, n int) []groupReport {
	evs := make([]groupReport, 1+r.IntN(n))
	for i := range evs {
		at := time.Duration(2+r.IntN(40)) * time.Second
		var e groupReport
		switch k := r.IntN(10); {
		case k < 3:
			e = groupReport{kind: "reply", member: "a", dest: 1 + r.IntN(2), at: at}
		case k < 6:
			e = groupReport{kind: "miss", member: "a", dest: 1 + r.IntN(2), waiting: at - time.Duration(1+r.IntN(3))*500*time.Millisecond, at: at}
		default:
			m := []string{"b", "c"}[r.IntN(2)]
			o := ledger.Answered
			if r.IntN(3) == 0 {
				o = ledger.Unanswered
			}
			e = groupReport{kind: "trial", member: m, outcome: o, dest: 1 + r.IntN(2), waiting: at - time.Second, at: at}
		}
		e.deliver = e.at + time.Duration(r.IntN(int(reportLateness/time.Second)))*time.Second
		evs[i] = e
	}
	r.Shuffle(len(evs), func(i, j int) { evs[i], evs[j] = evs[j], evs[i] })
	slices.SortStableFunc(evs, func(a, b groupReport) int { return cmp.Compare(a.deliver, b.deliver) })
	return evs
}

// runGroupSchedule delivers evs to a fresh group and returns the index after
// which a trial move the evidence names wasn't made, with the move, or -1.
func runGroupSchedule(t *testing.T, evs []groupReport) (bad int, move, selection string) {
	bad = -1
	synctest.Test(t, func(t *testing.T) {
		s, _ := passingProbesGroup(t, "a", "b", "c")
		s.selections[ledger.UDP].tag.Store("a")
		generation := s.detector.networkGeneration.Load()
		t0 := time.Now()
		dest := func(i int) string { return fmt.Sprintf("192.0.2.%d:53", i) }
		for i, e := range evs {
			time.Sleep(time.Until(t0.Add(e.deliver)))
			at, waiting := t0.Add(e.at), t0.Add(e.waiting)
			switch e.kind {
			case "reply":
				s.noteUserResponse(s.originAt(e.member, generation), "udp", dest(e.dest), at.Add(-time.Second), at)
			case "miss":
				s.noteUnansweredAt(s.originAt(e.member, generation), "udp", dest(e.dest), 0, waiting, waiting, at)
			case "trial":
				s.noteTrialOutcomeTo(s.trialOriginAt(e.member, generation, loadString(&s.selections[ledger.UDP].tag)), "udp", dest(e.dest), 0, e.outcome, waiting, waiting, at)
			}
			s.access.Lock()
			now, cur := time.Now(), s.selected("udp")
			m := s.trialEvidenceLocked("udp", now).Move
			if d, held := s.heldForTrialLocked(cur, "udp"); held {
				// Held on d: a move completed before the limit stands, and
				// from it on, a trial answer for d moves it.
				m, _ = s.detector.book.HeldMove(s.memberEvidenceLocked(cur), cur, ledger.UDP, d,
					s.streakLocked(cur, "udp").LimitAt, s.selections[ledger.UDP].since, now)
			}
			s.access.Unlock()
			if m != "" && m != cur {
				bad, move, selection = i, m, cur
				return
			}
		}
	})
	return bad, move, selection
}

// A trial move the evidence names is made by whatever delivery makes it so.
func TestGroupMakesTheTrialMoveItsEvidenceNames(t *testing.T) {
	r := rand.New(rand.NewPCG(21, 21))
	for range 1500 {
		evs := randomGroupSchedule(r, 12)
		k, move, cur := runGroupSchedule(t, evs)
		if k < 0 {
			continue
		}
		evs = evs[:k+1]
		for changed := true; changed; {
			changed = false
			for i := 0; i < len(evs); i++ {
				cand := slices.Delete(slices.Clone(evs), i, i+1)
				if k2, m2, c2 := runGroupSchedule(t, cand); k2 >= 0 {
					evs, move, cur, changed = cand[:k2+1], m2, c2, true
					i--
				}
			}
		}
		t.Fatalf("evidence names move %q but the selection is %q after %v", move, cur, evs)
	}
}

// heldEvent is a report of a UDP schedule around one hold, at its event
// times, from t0.
type heldEvent struct {
	kind                 string // reply, miss, trial
	member               string
	outcome              ledger.Outcome
	dest                 int
	handle               uint64
	started, waiting, at time.Duration
}

func (e heldEvent) String() string {
	return fmt.Sprintf("%s{%s o=%d d=%d h=%d st=%v w=%v at=%v}", e.kind, e.member, e.outcome, e.dest, e.handle, e.started, e.waiting, e.at)
}

// randomGroupHeldSchedule returns a UDP schedule around one hold: a answers a
// destination, then misses it on successive attempts, some on new handles,
// while trials through b and c answer it, answer elsewhere or go unanswered;
// a may answer it again, ending the hold.
func randomGroupHeldSchedule(r *rand.Rand) []heldEvent {
	sec := func(k int) time.Duration { return time.Duration(k) * time.Second }
	dest := 1 + r.IntN(2)
	elsewhere := 3 - dest
	evs := []heldEvent{{kind: "reply", member: "a", dest: dest, started: sec(1), at: sec(2)}}
	if r.IntN(3) == 0 {
		evs = append(evs, heldEvent{kind: "reply", member: "a", dest: elsewhere, started: sec(1), at: sec(2)})
	}
	seen := sec(2)
	var misses []time.Duration
	for range 2 + r.IntN(2) {
		started := seen + sec(r.IntN(3))
		seen = started + defaultUDPUnansweredAfter + time.Duration(r.IntN(3))*500*time.Millisecond
		d := dest
		if r.IntN(5) == 0 {
			d = elsewhere
		}
		evs = append(evs, heldEvent{kind: "miss", member: "a", dest: d, handle: uint64(1 + r.IntN(3)), started: started, waiting: started, at: seen})
		misses = append(misses, seen)
	}
	for range 1 + r.IntN(3) {
		at := misses[r.IntN(len(misses))] + time.Duration(r.IntN(9)-4)*500*time.Millisecond
		d := dest
		if r.IntN(4) == 0 {
			d = elsewhere
		}
		o := ledger.Answered
		if r.IntN(3) == 0 {
			o = ledger.Unanswered
		}
		evs = append(evs, heldEvent{kind: "trial", member: []string{"b", "c"}[r.IntN(2)], outcome: o, dest: d,
			started: at - defaultUDPUnansweredAfter, waiting: at - defaultUDPUnansweredAfter, at: at})
	}
	if r.IntN(3) == 0 {
		at := misses[r.IntN(len(misses))] + sec(r.IntN(4))
		evs = append(evs, heldEvent{kind: "reply", member: "a", dest: dest, started: at - time.Second, at: at})
	}
	return evs
}

// heldOutcome is what a group made of a delivery of a held schedule.
type heldOutcome struct {
	// acted is set when the selection moved before the last report.
	acted     bool
	selection string
	verdict   string
}

// deliverHeldSchedule delivers evs to a fresh group, each delay after its
// event, and returns, at end, the selection and trialMoveLocked's verdict.
func deliverHeldSchedule(t *testing.T, evs []heldEvent, delay []time.Duration, end time.Duration) heldOutcome {
	order := make([]int, len(evs))
	for i := range order {
		order[i] = i
	}
	slices.SortStableFunc(order, func(i, j int) int { return cmp.Compare(evs[i].at+delay[i], evs[j].at+delay[j]) })
	var out heldOutcome
	synctest.Test(t, func(t *testing.T) {
		s, obs := passingProbesGroup(t, "a", "b", "c")
		// b ranks first whenever its probe passes, so a release's target
		// doesn't hang on when the probes ran.
		obs["c"].Dial = func(context.Context) (net.Conn, error) { return slowProbeResponderConn(100 * time.Millisecond), nil }
		s.selections[ledger.UDP].tag.Store("a")
		gen := s.detector.networkGeneration.Load()
		t0 := time.Now()
		at := func(d time.Duration) time.Time { return t0.Add(d) }
		dest := func(i int) string { return fmt.Sprintf("192.0.2.%d:53", i) }
		for k, i := range order {
			e := evs[i]
			time.Sleep(time.Until(at(e.at + delay[i])))
			// The probes and releases the previous report started run
			// before this one, as they would in a live group.
			synctest.Wait()
			if k == len(order)-1 {
				out.acted = loadString(&s.selections[ledger.UDP].tag) != "a"
			}
			switch e.kind {
			case "reply":
				s.noteUserResponse(s.originAt(e.member, gen), "udp", dest(e.dest), at(e.started), at(e.at))
			case "miss":
				o := s.originAt(e.member, gen)
				o.handle = e.handle
				s.noteUnansweredAt(o, "udp", dest(e.dest), 0, at(e.started), at(e.waiting), at(e.at))
			case "trial":
				// As the data plane reports a trial conn's outcome: an answer
				// through the conn's report.
				o := s.trialOriginAt(e.member, gen, "a")
				if e.outcome == ledger.Answered {
					r := &connReport{s: s, origin: o, network: "udp", opened: at(e.started)}
					r.Response(at(e.at), dest(e.dest))
				} else {
					s.noteTrialOutcomeTo(o, "udp", dest(e.dest), 0, e.outcome, at(e.started), at(e.waiting), at(e.at))
				}
			}
		}
		time.Sleep(time.Until(at(end)))
		s.access.Lock()
		out.selection = s.selected("udp")
		out.verdict, _ = s.trialMoveLocked("udp", out.selection, time.Now())
		s.access.Unlock()
	})
	return out
}

// heldOrdersDiffer delivers evs in two report orders, the delays drawn from
// r within reportLateness, and describes how the outcomes differ where the
// evidence alone decides them, or returns "".
func heldOrdersDiffer(t *testing.T, r *rand.Rand, evs []heldEvent) string {
	delays := [2][]time.Duration{}
	end := time.Duration(0)
	for k := range delays {
		delays[k] = make([]time.Duration, len(evs))
		for i, e := range evs {
			delays[k][i] = time.Duration(r.IntN(9)) * 500 * time.Millisecond
			end = max(end, e.at+delays[k][i])
		}
	}
	end += 100 * time.Millisecond
	a, b := deliverHeldSchedule(t, evs, delays[0], end), deliverHeldSchedule(t, evs, delays[1], end)
	// A move made before the last report stands whatever later reports
	// show, and the trials reported after it are for another selection.
	if a.acted || b.acted {
		return ""
	}
	if a.selection != b.selection || a.verdict != b.verdict {
		return fmt.Sprintf("selection %q/%q, verdict %q/%q for %v with delays %v and %v", a.selection, b.selection, a.verdict, b.verdict, evs, delays[0], delays[1])
	}
	return ""
}

// Whichever order the reports of one set of events around a hold land in
// within reportLateness, a group that made no move before its last report
// ends on the same selection, with the same trial verdict: what it ends on
// is the evidence's, not the order's. A divergence where one order moved
// earlier, on the evidence reported so far, is outside it.
func TestGroupEndsOnTheEvidenceWhateverTheReportOrder(t *testing.T) {
	r := rand.New(rand.NewPCG(31, 31))
	for range 400 {
		if d := heldOrdersDiffer(t, r, randomGroupHeldSchedule(r)); d != "" {
			t.Fatal(d)
		}
	}
}

// FuzzGroupEndsOnTheEvidenceWhateverTheReportOrder is
// TestGroupEndsOnTheEvidenceWhateverTheReportOrder on fuzzed schedules and
// report orders.
func FuzzGroupEndsOnTheEvidenceWhateverTheReportOrder(f *testing.F) {
	f.Add(uint64(1), uint64(2))
	f.Fuzz(func(t *testing.T, s1, s2 uint64) {
		r := rand.New(rand.NewPCG(s1, s2))
		if d := heldOrdersDiffer(t, r, randomGroupHeldSchedule(r)); d != "" {
			t.Fatal(d)
		}
	})
}

// A trial's answer is judged with its own outcome: b's answer, seen before
// c's, makes b's own earlier miss obsolete, and the move then goes to b
// whichever order the reports land in, not to c, whose answer would win
// were b's answer acted on before b's trial outcome was in.
func TestGroupJudgesATrialAnswerWithItsOutcome(t *testing.T) {
	sec := func(x float64) time.Duration { return time.Duration(x * float64(time.Second)) }
	evs := []heldEvent{
		{kind: "reply", member: "a", dest: 1, started: sec(1), at: sec(2)},
		{kind: "miss", member: "a", dest: 1, handle: 1, started: sec(6.5), waiting: sec(6.5), at: sec(9)},
		{kind: "trial", member: "b", outcome: ledger.Unanswered, dest: 1, started: sec(3), waiting: sec(3), at: sec(4.5)},
		{kind: "trial", member: "b", outcome: ledger.Answered, dest: 1, started: sec(8), waiting: sec(8), at: sec(9.5)},
		{kind: "trial", member: "c", outcome: ledger.Answered, dest: 2, started: sec(8.5), waiting: sec(8.5), at: sec(10)},
	}
	for _, delay := range [][]time.Duration{{0, sec(4), sec(4), sec(0.5), sec(2.5)}, {sec(1), sec(0.5), sec(1), sec(3), sec(1)}} {
		out := deliverHeldSchedule(t, evs, delay, sec(13.1))
		assert.False(t, out.acted)
		assert.Equal(t, "b", out.selection, "delays %v", delay)
	}
}
