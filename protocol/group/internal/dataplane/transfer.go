package dataplane

import (
	"time"
)

func (w *watchdog) readWaitEndLocked(now time.Time) time.Time {
	if w.readSince.IsZero() {
		return time.Time{}
	}
	if w.timeoutAt.IsZero() {
		return now
	}
	if now.Sub(w.timeoutAt) > FreshnessWindow {
		return time.Time{}
	}
	return w.timeoutAt
}

func (w *watchdog) freezeSinceLocked(now time.Time) time.Time {
	end := w.readWaitEndLocked(now)
	if end.IsZero() || now.Sub(w.lastReadAt) >= w.idle {
		return time.Time{}
	}
	since := w.readSince
	if since.Before(w.lastReadAt) {
		since = w.lastReadAt
	}
	if end.Sub(since) < transferFreezeAfter {
		return time.Time{}
	}
	return since
}

// ReadWindow returns the read signal, its observation interval and the number of bytes received.
func (w *Stream) ReadWindow() (ReadSignal, time.Time, time.Time, uint64) {
	w.ioMu.Lock()
	defer w.ioMu.Unlock()
	received := w.received
	if w.peerClosed.Load() {
		return NoSignal, time.Time{}, time.Time{}, received
	}
	now := time.Now()
	if !w.lastWasWrite || w.unanswered < MinUnanswered {
		if w.proven.Load() && w.progress.multiple && received >= fastTransferBytes {
			// A long parked read can be an idle pooled connection expiring at reuse.
			if since := w.freezeSinceLocked(now); !since.IsZero() && now.Sub(since) <= 2*transferFreezeAfter {
				return FrozenTransfer, since, now, received
			}
		}
		if !w.lastWasWrite && w.progress.slow && now.Sub(w.lastReadAt) < UnansweredAfter {
			return SlowTransfer, w.lastReadAt, now, received
		}
	}
	if w.readStarted.Load() && w.unanswered > 0 && !w.answered.Load() && !w.responded.Load() && !w.firstWriteAt.IsZero() {
		first := w.firstWriteAt
		if w.readSince.After(first) {
			first = w.readSince
		}
		if end := w.readWaitEndLocked(now); end.After(first) {
			return MissingResponse, first, end, received
		}
	}
	return NoSignal, time.Time{}, time.Time{}, received
}

const (
	// Allow a second beyond the three-second wait for a fourth 16 KiB write sharing a 16 KiB/s cap.
	transferFreezeAfter        = 4 * time.Second
	fastTransferBytes          = 16 << 10
	fastTransferWindow         = time.Second / 2
	slowTransferWindow         = 5 * time.Second
	slowTransferBytesPerSecond = 8 << 10
)

type transferProgress struct {
	multiple                  bool
	waited                    time.Duration
	bytes                     int64
	sampling, slow, streaming bool
	reads                     int
	// slowRead is whether the last sample was one slow bulk read. Two in a row
	// mark a slow transfer, as either alone may have waited on an idle sender.
	slowRead bool
}

func (p *transferProgress) read(n int, start, end, previous time.Time, unanswered uint64, measureThroughput, trial bool) bool {
	if !previous.IsZero() && start.Sub(previous) > EarlyConfirmAfter {
		previous = time.Time{}
		*p = transferProgress{}
	}
	if unanswered >= MinUnanswered {
		p.multiple = false
	} else if !previous.IsZero() && !start.Before(previous) {
		p.multiple = true
	}
	p.streaming = p.streaming || !previous.IsZero() || n >= fastTransferBytes
	if !measureThroughput {
		return false
	}
	if start.Before(previous) {
		start = previous
	}
	p.waited += end.Sub(start)
	p.bytes += int64(n)
	if !p.sampling {
		p.sampling = p.bytes >= fastTransferBytes && (trial || p.waited <= fastTransferWindow)
		if p.sampling || !trial && p.waited >= fastTransferWindow {
			p.waited, p.bytes = 0, 0
		}
		return false
	}
	p.reads++
	if p.bytes >= fastTransferBytes && p.waited <= fastTransferWindow {
		p.slow = false
	}
	if p.waited >= slowTransferWindow {
		enough := p.bytes >= slowTransferBytesPerSecond*int64(p.waited/time.Millisecond)/1000
		improved := trial && p.reads > 1 && enough
		slowRead := p.reads == 1 && !enough && n >= fastTransferBytes && unanswered < MinUnanswered
		p.slow = p.reads > 1 && !enough || slowRead && p.slowRead
		p.slowRead = slowRead
		p.waited, p.bytes, p.reads = 0, 0, 0
		return improved
	}
	return false
}

// ReadSignal distinguishes missing replies, frozen transfers and slow progress.
type ReadSignal uint8

const (
	// NoSignal means there is no actionable read evidence.
	NoSignal ReadSignal = iota
	// MissingResponse spans the first reply wait through timeout or observation.
	MissingResponse
	// FrozenTransfer spans a stalled read after a proven transfer through observation.
	FrozenTransfer
	// SlowTransfer spans the last completed read to observation after sustained low throughput.
	SlowTransfer
)
