package admission

// sweepIdle visits the next part of the flows, so that idleSweepTicks calls
// visit every flow, and ends those that have been stalled for
// Limits.StallTimeoutSeconds or idle for Limits.IdleTimeoutSeconds. A flow
// that is both is ended as stalled. It also counts the flows it leaves open
// that have been stalled for stalledAge, for Stats. The registry's clock
// calls it once a tick.
//
// It visits a few shards a call, one at a time: an identified flow where its
// device lists it, an unidentified one where its address does. With the
// limits not enforced it ends nothing and counts each flow it would have
// ended, once for each of the two reasons.
func (r *Registry) sweepIdle() {
	lim := r.limits.Load()
	idleTimeout, stallTimeout := ticks(lim.IdleTimeoutSeconds), ticks(lim.StallTimeoutSeconds)
	now := r.now.Load()
	var (
		stalled                       int32 // the flows of the shard left open that are stalled
		endedStalled                  int
		observedStalled, observedIdle int
	)
	// due reports whether the sweep takes f off the list it found it in: f
	// has been stalled or idle for the timeout, the limits are enforced, and
	// nobody else is ending it.
	due := func(f *flow) bool {
		since := f.stalledSince()
		switch {
		case stallTimeout > 0 && now-since >= stallTimeout:
			if !lim.Enforce {
				if f.flagOnce(flagStallCounted) {
					observedStalled++
				}
			} else if f.claimed.CompareAndSwap(false, true) {
				endedStalled++
				return true
			}
		case idleTimeout > 0 && now-f.active.Load() >= idleTimeout:
			if !lim.Enforce {
				if f.flagOnce(flagIdleCounted) {
					observedIdle++
				}
			} else if f.claimed.CompareAndSwap(false, true) {
				return true
			}
		}
		if now-since >= stalledAge {
			stalled++
		}
		return false
	}

	const shards = (shardCount + idleSweepTicks - 1) / idleSweepTicks
	for i := range shards {
		index := (r.idleCursor + i) % shardCount
		stalled = 0

		devices := &r.devices[index]
		devices.mu.Lock()
		for _, d := range devices.devices {
			for kind := range d.flows {
				// Removing a flow moves the list's last one into its place.
				for j := 0; j < len(d.flows[kind]); {
					if f := d.flows[kind][j]; due(f) {
						r.devRemove(devices, d, f)
						r.idleVictims = append(r.idleVictims, f)
					} else {
						j++
					}
				}
			}
		}
		devices.mu.Unlock()

		addrs := &r.addrs[index]
		addrs.mu.Lock()
		for _, a := range addrs.addresses {
			for kind := range a.flows[unidentifiedClass] {
				for j := 0; j < len(a.flows[unidentifiedClass][kind]); {
					if f := a.flows[unidentifiedClass][kind][j]; due(f) {
						r.addrRemove(a, f)
						r.idleVictims = append(r.idleVictims, f)
					} else {
						j++
					}
				}
			}
		}
		addrs.mu.Unlock()

		r.stalledFlows.Add(int64(stalled - r.stalledIn[index]))
		r.stalledIn[index] = stalled
	}
	r.idleCursor = (r.idleCursor + shards) % shardCount

	for _, f := range r.idleVictims {
		r.unlink(f)
	}
	r.closers.closeFlows(r.idleVictims)
	r.counters.evicted(reasonStalled, true, endedStalled)
	r.counters.evicted(reasonIdle, true, len(r.idleVictims)-endedStalled)
	r.counters.evicted(reasonStalled, false, observedStalled)
	r.counters.evicted(reasonIdle, false, observedIdle)
	clear(r.idleVictims)
	r.idleVictims = r.idleVictims[:0]
}
