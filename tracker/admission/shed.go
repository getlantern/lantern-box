package admission

import (
	"slices"
	"time"
)

const (
	// maxShedAge is the idle time, in clock ticks, past which Shed treats
	// flows as equally idle. It bounds the buckets Shed orders flows into.
	maxShedAge = 1<<16 - 1

	// shedIdleAge is the idle time, in clock ticks, from which Shed takes a
	// flow whatever its device or source holds: a flow that has moved
	// nothing for that long is waiting on a stalled peer or is not in use.
	shedIdleAge = int32(5 * time.Second / clockInterval)
)

type shedEntry struct {
	f   *flow
	key int32 // index into shedScratch.keys
	// age is the flow's idle time in clock ticks, then its sort bucket.
	age          int32
	unidentified bool
	idle         bool // idle for shedIdleAge or longer
	stalled      bool // stalled for stalledAge or longer
}

// shedKey is one device or source in a Shed call: how many flows in use it
// holds, and how many of them the call has chosen.
type shedKey struct {
	inUse, taken int32
}

// quota is how many of the key's flows in use a Shed call takes before it
// has run out of other flows: half, and one where that is none.
func (k *shedKey) quota() int32 {
	return max(1, k.inUse/2)
}

// shedScratch is the working memory of Shed, kept between calls and guarded
// by Registry.shedMu.
type shedScratch struct {
	entries []shedEntry
	keys    []shedKey
	buckets []int32
	order   []int32
	// stalled is the stalled flows: for each, since when it has been
	// stalled in the high half and its index into entries in the low half,
	// so that sorting the numbers puts the longest stalled first.
	stalled []int64
	victims []*flow
}

// Shed ends up to n flows and returns how many.
//
// It takes first the flows that have been stalled for five seconds, the
// longest stalled first, whoever holds them and however many of them one
// device or source holds: a flow whose data has nowhere to go is the one that
// holds memory, and it is of no use to its client.
//
// The other flows it takes in the order of unidentified flows first, then
// identified ones, each group least recently active first across all sources
// or devices, and it goes through that order up to three times:
//
//   - first for the flows that have moved nothing for five seconds, however
//     many of them one device or source holds;
//   - then for the flows in use, taking from one device or source no more
//     than half of those it holds, or one if it holds one;
//   - then, if every other flow has been taken, for the rest.
//
// So a device in use loses nothing while stalled or idle flows are left,
// whoever holds them. After that the half is a preference, not a bound: a
// call spreads what it takes so that no device or source loses more than
// half of its flows in use while another has not yet lost its half, and a
// call that asks for more than those halves takes the rest too.
//
// The flows it returns are out of the registry and its counts when it
// returns. Their connections are closed by the registry's closers, so Shed
// does not wait on a client; a flow's memory is free once that close is done.
//
// The cost is linear in the number of open flows.
func (r *Registry) Shed(n int) int {
	if n <= 0 {
		return 0
	}
	r.shedMu.Lock()
	defer r.shedMu.Unlock()
	s := &r.shed

	// List the identified flows by device and the unidentified ones by
	// source.
	now := r.now.Load()
	var oldest int32
	list := func(flows *[2][]*flow, unidentified bool) {
		keyIndex := int32(len(s.keys))
		s.keys = append(s.keys, shedKey{})
		for _, flows := range flows {
			for _, f := range flows {
				age := int32(min(max(now-f.active.Load(), 0), maxShedAge))
				oldest = max(oldest, age)
				since := f.stalledSince()
				stalled := now-since >= stalledAge
				if stalled {
					s.stalled = append(s.stalled, since<<32|int64(len(s.entries)))
				}
				s.entries = append(s.entries, shedEntry{f: f, key: keyIndex, age: age, unidentified: unidentified, stalled: stalled})
			}
		}
	}
	for i := range r.devices {
		sh := &r.devices[i]
		sh.mu.Lock()
		for _, d := range sh.devices {
			list(&d.flows, false)
		}
		sh.mu.Unlock()
	}
	for i := range r.addrs {
		sh := &r.addrs[i]
		sh.mu.Lock()
		for _, a := range sh.addresses {
			if a.unidentified() > 0 {
				list(&a.flows[unidentifiedClass], true)
			}
		}
		sh.mu.Unlock()
	}

	// Order the flows with a counting sort: unidentified before identified,
	// and within each the longest idle first.
	span := oldest + 1
	s.buckets = resize(s.buckets, int(2*span)+1)
	clear(s.buckets)
	for i := range s.entries {
		e := &s.entries[i]
		if e.idle = e.age >= shedIdleAge; !e.idle && !e.stalled {
			s.keys[e.key].inUse++
		}
		e.age = oldest - e.age
		if !e.unidentified {
			e.age += span
		}
		s.buckets[e.age+1]++
	}
	for i := 1; i < len(s.buckets); i++ {
		s.buckets[i] += s.buckets[i-1]
	}
	s.order = resize(s.order, len(s.entries))
	for i := range s.entries {
		b := s.entries[i].age
		s.order[s.buckets[b]] = int32(i)
		s.buckets[b]++
	}

	// Take the stalled flows, the longest stalled first, then the idle flows
	// in order, then the flows in use within each key's quota, then the ones
	// that skipped it. A pass that does not reach n has taken everything it
	// could, so the next one finds only what it left.
	n = min(n, len(s.entries))
	slices.Sort(s.stalled)
	for _, v := range s.stalled {
		if len(s.victims) == n {
			break
		}
		e := &s.entries[int32(v)]
		s.victims = append(s.victims, e.f)
		e.f = nil
	}
	for _, i := range s.order {
		if len(s.victims) == n {
			break
		}
		if e := &s.entries[i]; e.idle && e.f != nil {
			s.victims = append(s.victims, e.f)
			e.f = nil
		}
	}
	for _, i := range s.order {
		if len(s.victims) == n {
			break
		}
		e := &s.entries[i]
		if e.f == nil {
			continue
		}
		if k := &s.keys[e.key]; k.taken < k.quota() {
			k.taken++
			s.victims = append(s.victims, e.f)
			e.f = nil
		}
	}
	for _, i := range s.order {
		if len(s.victims) == n {
			break
		}
		if e := &s.entries[i]; e.f != nil {
			s.victims = append(s.victims, e.f)
		}
	}

	// The flows leave the registry here; their connections are closed by
	// the registry's closers.
	ended := s.victims[:0]
	for _, f := range s.victims {
		// A flow that ended since it was listed is not this call's.
		if f.claimed.CompareAndSwap(false, true) {
			r.unlink(f)
			ended = append(ended, f)
		}
	}
	r.closers.closeFlows(ended)
	closed := len(ended)
	r.counters.evicted(reasonShed, true, closed)

	// Drop the flows the scratch memory refers to, so that it holds no
	// closed connection until the next call.
	clear(s.entries)
	clear(s.victims)
	s.entries, s.keys, s.stalled, s.victims = s.entries[:0], s.keys[:0], s.stalled[:0], s.victims[:0]
	return closed
}

// resize returns s with length n, reusing its memory when it is large enough.
// The contents are unspecified.
func resize(s []int32, n int) []int32 {
	if cap(s) < n {
		return make([]int32, n)
	}
	return s[:n]
}
