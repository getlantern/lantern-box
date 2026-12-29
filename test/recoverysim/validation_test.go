package recoverysim

import (
	"fmt"
	"strings"
	"sync"
	"testing/synctest"
	"time"
)

func integrityError(events []opEvent) string {
	for _, e := range events {
		if !e.ok && strings.HasPrefix(e.err, "integrity") {
			return e.err
		}
	}
	return ""
}

func (tr *trial) requireOutage(start, end time.Time) {
	for _, e := range tr.j.snapshot() {
		if !e.ok && !e.end.Before(start) && !e.end.After(end) {
			return
		}
	}
	tr.fixtureFailed("outage caused no foreground failure")
}

func (tr *trial) failedDuring(e opEvent, from, to time.Time) bool {
	if e.ok || !e.end.After(from) {
		return false
	}
	return !e.end.After(to) || tr.sc.work != persistentTCP && e.start.Before(to)
}

func (tr *trial) observeEnd() {
	sleepUntil(tr.trialEnd)
	tr.j.drain(tr.trialEnd, max(shortTimeout, tr.sc.clientTimeout))
}

// drain observes the outcome of an exchange issued before the cutoff without extending the recovery budget.
func (j *journal) drain(end time.Time, timeout time.Duration) {
	j.mu.Lock()
	pending := j.pending
	if pending.IsZero() || !pending.Before(end) {
		j.mu.Unlock()
		return
	}
	done := make(chan struct{})
	j.drained = done
	j.mu.Unlock()
	select {
	case <-done:
	case <-time.After(time.Until(pending.Add(timeout + 2*time.Millisecond))):
		synctest.Wait()
		j.mu.Lock()
		if j.pending.Equal(pending) {
			j.events = append(j.events, opEvent{start: pending, end: pending.Add(timeout), err: "outstanding at deadline"})
		}
		j.mu.Unlock()
	}
}

type deliveries struct {
	mu     sync.Mutex
	seen   map[uint64]byte
	replay string
}

func (d *deliveries) record(attempt uint64, path byte) {
	if d == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.seen == nil {
		d.seen = make(map[uint64]byte)
	}
	if prev, ok := d.seen[attempt]; ok && d.replay == "" {
		d.replay = fmt.Sprintf("integrity: repeated delivery of attempt %d on paths %d and %d", attempt, prev, path)
	}
	d.seen[attempt] = path
}

func (d *deliveries) failure() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.replay
}
