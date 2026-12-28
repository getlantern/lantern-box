package admission

import (
	"cmp"
	"slices"
	"sync"
	"time"
)

const (
	// replaceOwnIdleAge is the idle time, in clock ticks, from which a
	// device's or source's own flow is given up for its new one.
	replaceOwnIdleAge = int64(5 * time.Second / clockInterval)

	// replaceAnyIdleAge is the idle time, in clock ticks, from which a flow
	// is given up for the new flow of another device or source.
	replaceAnyIdleAge = int64(30 * time.Second / clockInterval)

	// victimQueueSize is the most flows one scan of the registry queues to
	// be given up. With a scan a clock tick at most, it is also the most
	// stalled and idle flows a second that are replaced by flows of other
	// devices and sources.
	victimQueueSize = 256

	// heaviestPerTick is the most flows a clock tick that the devices and
	// sources holding the most give up to those holding fewer, so that a
	// flood of new devices or sources cannot turn the proxy's flows over
	// faster.
	heaviestPerTick = 256

	// heaviestTries is how many of the keys holding the most are looked at
	// for one that holds enough more than the new flow's own.
	heaviestTries = 4
)

// exchanged is how exchange went.
type exchanged int

const (
	// exchangedOwn: a flow of the new flow's own device or source gave way.
	exchangedOwn exchanged = iota
	// exchangedOther: a flow of another device or source gave way.
	exchangedOther
	// exchangeRefused: no flow gave way, and the new flow is out of the
	// registry again.
	exchangeRefused
	// exchangeMoot: something else ended the new flow first, so there was
	// nothing to make room for and nothing left to refuse.
	exchangeMoot
)

// exchange ends a flow in exchange for f, under AdmitByReplacement or
// AdmitNone. admit calls it for a flow that is listed and counted and for
// which no cap ended a flow, so that the number of open flows does not grow.
// With no flow to end, f is taken out of the registry again and counted as
// refused.
//
// The flow that gives way is one that f's own device or source can spare:
// stalled, or idle. Only AdmitByReplacement goes on to the flows of others,
// so under AdmitNone a device or source with no other open flow has nothing
// to give and is refused.
func (r *Registry) exchange(f *flow, mode AdmitMode, now int64) exchanged {
	if f.claimed.Load() {
		return exchangeMoot
	}
	// A flow that gives way makes room for f only if it was settled. One
	// that admit has not settled, which can be seconds old where its
	// admission was held up, is a flow for which nothing has given way yet:
	// it is ended all the same, having been chosen, and f cannot stay for it.
	held := 0
	for {
		victim, others, listed := r.claimOwnIdle(f, now)
		if !listed {
			return exchangeMoot
		}
		held = others
		if victim == nil {
			break
		}
		settled := victim.settled.Load()
		r.end(victim)
		r.counters.evicted(reasonReplaced, true, 1)
		if settled {
			return exchangedOwn
		}
	}
	if mode == AdmitByReplacement {
		reason := reasonReplaced
		victim := r.victims.take(r, now)
		if victim == nil {
			victim, reason = r.claimFromHeaviest(f, held, now), reasonReplacedHeaviest
		}
		if victim != nil {
			settled := victim.settled.Load()
			r.end(victim)
			r.counters.evicted(reason, true, 1)
			if settled {
				return exchangedOther
			}
		}
	}
	if !f.claimed.CompareAndSwap(false, true) {
		return exchangeMoot
	}
	r.unlink(f)
	r.counters.refused(reasonAdmissionClosed, true)
	return exchangeRefused
}

// claimOwnIdle looks among the other flows of f's device, or of its source
// if f is unidentified, for one stalled for stalledAge or idle for
// replaceOwnIdleAge, the longest stalled first, and returns it claimed and
// off the device or source. It also returns how many flows those others are,
// and reports false if f is no longer listed there. Of a device or source
// holding more than scanLimit flows it looks at that many, other ones each
// time.
func (r *Registry) claimOwnIdle(f *flow, now int64) (victim *flow, held int, listed bool) {
	// f itself is neither stalled nor idle: it became active when it was
	// admitted, and has not moved any data yet.
	if f.identified {
		sh := f.devSh
		sh.mu.Lock()
		defer sh.mu.Unlock()
		if f.devIdx < 0 {
			return nil, 0, false
		}
		d := f.dev
		held = d.total() - 1
		if victim = claimSampledSpare(now, &d.scan, d.flows[streamFlow], d.flows[packetFlow]); victim != nil {
			r.devRemove(sh, d, victim)
		}
		return victim, held, true
	}
	sh := f.addrSh
	sh.mu.Lock()
	defer sh.mu.Unlock()
	if f.addrIdx < 0 {
		return nil, 0, false
	}
	a := f.addr
	held = a.unidentified() - 1
	unidentified := &a.flows[unidentifiedClass]
	if victim = claimSampledSpare(now, &a.scan, unidentified[streamFlow], unidentified[packetFlow]); victim != nil {
		r.addrRemove(a, victim)
	}
	return victim, held, true
}

// tickBudget allows a number of events a clock tick. Its owner's lock guards
// it. The tick it counts in only moves forward: a caller that read the clock
// before the tick changed is counted in the current one, and does not start
// the count over.
type tickBudget struct {
	tick int64
	used int
}

// take counts one event against limit, in the current tick or in now if that
// is later, and returns that tick. It reports false, counting nothing, if the
// tick's events are used up.
func (b *tickBudget) take(now int64, limit int) (tick int64, ok bool) {
	if now > b.tick {
		b.tick, b.used = now, 0
	}
	if b.used >= limit {
		return b.tick, false
	}
	b.used++
	return b.tick, true
}

// giveBack takes back an event counted in tick, unless the tick is over.
func (b *tickBudget) giveBack(tick int64) {
	if b.tick == tick && b.used > 0 {
		b.used--
	}
}

// heaviestLimiter holds the flows taken from the heaviest keys to
// heaviestPerTick a clock tick.
type heaviestLimiter struct {
	mu     sync.Mutex
	budget tickBudget
}

// reserve counts one more flow taken, in the tick it returns, and reports
// false if the tick allows no more. release gives back a flow that was not
// taken after all.
func (l *heaviestLimiter) reserve(now int64) (tick int64, ok bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.budget.take(now, heaviestPerTick)
}

func (l *heaviestLimiter) release(tick int64) {
	l.mu.Lock()
	l.budget.giveBack(tick)
	l.mu.Unlock()
}

// claimFromHeaviest claims a flow, in use or not, of a device or source that
// holds at least two more flows than held, the count of the other flows of
// the key the new flow f is for, and takes it off that key. It returns nil if
// it finds none, or if heaviestPerTick flows have been taken this way in the
// clock tick now.
//
// It looks only among the keys that hold the most: up to heaviestTries keys
// of the highest bucket of the devices' rank and as many of the sources',
// the rank with the higher bucket first. A key of such a bucket holds more
// than half as many flows as the one that holds the most of its rank. Both
// ranks are tried because their highest buckets can be the same one, in
// which a key of one rank holds enough and those of the other do not. The
// flow it takes, of up to scanLimit of the key's flows, is the one stalled
// for the longest, and if none is stalled the least recently active.
func (r *Registry) claimFromHeaviest(f *flow, held int, now int64) *flow {
	ranks := [2]*keyRank{&r.sourceRank, &r.deviceRank}
	tops := [2]int32{ranks[0].top.Load(), ranks[1].top.Load()}
	if tops[1] > tops[0] {
		ranks[0], ranks[1] = ranks[1], ranks[0]
		tops[0], tops[1] = tops[1], tops[0]
	}
	// No key of the highest bucket holds enough: nothing to look at, and
	// nothing to count against the limit.
	if bucketLimit(tops[0]) < held+2 {
		return nil
	}
	tick, ok := r.heaviest.reserve(now)
	if !ok {
		return nil
	}
	for i, rank := range ranks {
		if bucketLimit(tops[i]) < held+2 {
			break
		}
		if victim := r.claimFromRank(rank, f, held, now); victim != nil {
			return victim
		}
	}
	r.heaviest.release(tick)
	return nil
}

// claimFromRank is claimFromHeaviest for the keys of one rank.
func (r *Registry) claimFromRank(rank *keyRank, f *flow, held int, now int64) *flow {
	for range heaviestTries {
		n := rank.heaviest()
		if n == nil {
			return nil
		}
		var victim *flow
		if d := n.device; d != nil {
			d.sh.mu.Lock()
			if d.total() >= held+2 {
				if victim = claimSampled(f, now, &d.scan, d.flows[streamFlow], d.flows[packetFlow]); victim != nil {
					r.devRemove(d.sh, d, victim)
				}
			}
			d.sh.mu.Unlock()
		} else {
			a := n.source
			a.sh.mu.Lock()
			if a.unidentified() >= held+2 {
				unidentified := &a.flows[unidentifiedClass]
				if victim = claimSampled(f, now, &a.scan, unidentified[streamFlow], unidentified[packetFlow]); victim != nil {
					r.addrRemove(a, victim)
				}
			}
			a.sh.mu.Unlock()
		}
		if victim != nil {
			return victim
		}
	}
	return nil
}

// victimQueue is the flows of the whole proxy to give up next under
// AdmitByReplacement, as the registry's last scan found them: first those
// stalled for stalledAge, the longest stalled first, then those idle for
// replaceAnyIdleAge, unidentified before identified, least recently active
// first.
// A scan fills it when it has run empty, once a clock tick at most, so a
// flood of new flows with nothing left to replace costs each of them a look
// at an empty queue and no scan. It gives up victimQueueSize flows a clock
// tick at most, whatever a scan of an earlier tick left in it.
//
// A queued flow that closes stays queued, and so do its connections, until
// its turn comes, the next scan or a change of mode: at most victimQueueSize
// closed flows at a time, and only under AdmitByReplacement. The queue holds
// nothing while another mode is set.
type victimQueue struct {
	mu      sync.Mutex
	entries []queuedVictim
	next    int // the first entry not yet taken
	// filled and filledAt are whether and when the registry was last scanned
	// since the queue was reset.
	filled   bool
	filledAt int64
	budget   tickBudget // the flows given up in the current tick
}

type queuedVictim struct {
	f *flow
	// rank orders the queue, lowest first. Of a stalled flow it is since
	// when it has been stalled, less rankStep, so below zero; of an idle one
	// it is when the flow was last active, with the identified flows
	// rankStep after the unidentified ones.
	rank int64
}

// rankStep sets the groups of the queue apart. No clock value comes near it.
const rankStep = 1 << 48

// still reports whether the queued flow is what it was queued as: stalled
// for stalledAge, or idle for replaceAnyIdleAge.
func (v queuedVictim) still(now int64) bool {
	if v.rank < 0 {
		return now-v.f.stalledSince() >= stalledAge
	}
	return now-v.f.active.Load() >= replaceAnyIdleAge
}

// take claims and returns the next queued flow that is still open and still
// stalled or idle, as it was queued, or nil if there is none.
func (q *victimQueue) take(r *Registry, now int64) *flow {
	q.mu.Lock()
	defer q.mu.Unlock()
	tick, ok := q.budget.take(now, victimQueueSize)
	if !ok {
		return nil
	}
	for {
		for q.next < len(q.entries) {
			v := q.entries[q.next]
			q.entries[q.next].f = nil
			q.next++
			if v.still(now) && v.f.claimed.CompareAndSwap(false, true) {
				return v.f
			}
		}
		// A caller that read the clock before the last scan does not scan
		// again. The mode is read again here: a flow that began to be
		// admitted under AdmitByReplacement can get here after the mode
		// has changed and the queue was reset, and would fill it for nobody.
		if q.filled && now <= q.filledAt || AdmitMode(r.mode.Load()) != AdmitByReplacement {
			q.budget.giveBack(tick)
			return nil
		}
		q.fill(r, now)
	}
}

// reset empties the queue, so that it refers to no flow.
func (q *victimQueue) reset() {
	q.mu.Lock()
	clear(q.entries)
	q.entries, q.next, q.filled = q.entries[:0], 0, false
	q.mu.Unlock()
}

// fill scans the registry for the victimQueueSize flows to give up first.
// It keeps them in a heap with the last of them on top while it scans, and
// sorts them at the end.
func (q *victimQueue) fill(r *Registry, now int64) {
	q.entries, q.next = q.entries[:0], 0
	offer := func(f *flow, rank int64) {
		if f.claimed.Load() {
			return
		}
		if since := f.stalledSince(); now-since >= stalledAge {
			rank = since - rankStep
		} else if active := f.active.Load(); now-active >= replaceAnyIdleAge {
			rank += active
		} else {
			return
		}
		switch {
		case len(q.entries) < victimQueueSize:
			q.entries = append(q.entries, queuedVictim{f, rank})
			q.up(len(q.entries) - 1)
		case rank < q.entries[0].rank:
			q.entries[0] = queuedVictim{f, rank}
			q.down(0)
		}
	}
	for i := range r.devices {
		sh := &r.devices[i]
		sh.mu.Lock()
		for _, d := range sh.devices {
			for _, flows := range d.flows {
				for _, f := range flows {
					offer(f, rankStep)
				}
			}
		}
		sh.mu.Unlock()
	}
	for i := range r.addrs {
		sh := &r.addrs[i]
		sh.mu.Lock()
		for _, a := range sh.addresses {
			for _, flows := range a.flows[unidentifiedClass] {
				for _, f := range flows {
					offer(f, 0)
				}
			}
		}
		sh.mu.Unlock()
	}
	slices.SortFunc(q.entries, func(a, b queuedVictim) int { return cmp.Compare(a.rank, b.rank) })
	q.filled, q.filledAt = true, now
}

// up restores the heap after entry i was added at its end.
func (q *victimQueue) up(i int) {
	for i > 0 {
		parent := (i - 1) / 2
		if q.entries[parent].rank >= q.entries[i].rank {
			return
		}
		q.entries[parent], q.entries[i] = q.entries[i], q.entries[parent]
		i = parent
	}
}

// down restores the heap after entry i was replaced.
func (q *victimQueue) down(i int) {
	for {
		largest := i
		for child := 2*i + 1; child <= 2*i+2 && child < len(q.entries); child++ {
			if q.entries[child].rank > q.entries[largest].rank {
				largest = child
			}
		}
		if largest == i {
			return
		}
		q.entries[largest], q.entries[i] = q.entries[i], q.entries[largest]
		i = largest
	}
}
