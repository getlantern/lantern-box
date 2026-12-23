package autoselect

import (
	"slices"
	"sync/atomic"
	"time"

	"github.com/getlantern/lantern-box/adapter"
	"github.com/getlantern/lantern-box/protocol/group/autoselect/internal/ledger"
	"github.com/getlantern/lantern-box/protocol/group/internal/dataplane"
)

// The selector serializes evidence and outage updates under access.
type degradationDetector struct {
	book                        *ledger.Book
	outageSince, outageEvidence time.Time
	pastOutages                 []timeSpan
	networkUpAt                 time.Time
	// networkGeneration fences work across interface changes; written under access.
	networkGeneration atomic.Uint64
	// networkChanges holds, oldest first and guarded by access, the network
	// changes within reportLateness of the latest: whatever a report may
	// still need to place its I/O before or after.
	networkChanges []networkChange
}

// networkChange is when the network generation became generation.
type networkChange struct {
	generation uint64
	at         time.Time
}

type timeSpan struct{ from, to time.Time }

// maxPastOutages bounds the past outages kept: a probe outlives few.
const maxPastOutages = 4

// seenOnItsNetworkLocked reports whether I/O seen at at, on a conn of network
// generation generation, came no later than the change that ended that
// generation, if one has: I/O after it may be the old network's, not the
// member's.
func (d *degradationDetector) seenOnItsNetworkLocked(generation uint64, at time.Time) bool {
	if d.matchesGenerationLocked(generation) {
		return true
	}
	for _, c := range d.networkChanges {
		if c.generation == generation+1 {
			return !at.After(c.at)
		}
	}
	// It ended longer than reportLateness ago, before any I/O still
	// reportable.
	return false
}

func (d *degradationDetector) setupInEraLocked(origin connOrigin) bool {
	return d.inEraLocked(origin.setupStarted)
}

func (d *degradationDetector) inEraLocked(started time.Time) bool {
	return d.book.InEra(started)
}

func (d *degradationDetector) outageSuspectedLocked() bool {
	return !d.outageSince.IsZero()
}

// startedInOutageLocked reports whether a probe started at started ran into
// an outage of the device's own network: one suspected now, or a past one,
// from its evidence to its end.
func (d *degradationDetector) startedInOutageLocked(started time.Time) bool {
	return d.outageSuspectedLocked() || slices.ContainsFunc(d.pastOutages, func(o timeSpan) bool {
		return !started.Before(o.from) && started.Before(o.to)
	})
}

// lastOutageEndLocked returns when the latest outage suspicion was cleared,
// or zero if none was.
func (d *degradationDetector) lastOutageEndLocked() time.Time {
	if len(d.pastOutages) == 0 {
		return time.Time{}
	}
	return d.pastOutages[len(d.pastOutages)-1].to
}

// outageEvidenceLocked reports whether a failure on a conn opened at opened
// says more about an outage of the device's own network than about its
// member: an outage is suspected, or the conn was opened before the latest
// one ended. Such failures aren't counted.
func (d *degradationDetector) outageEvidenceLocked(opened time.Time) bool {
	return d.outageSuspectedLocked() || (!opened.IsZero() && opened.Before(d.lastOutageEndLocked()))
}

func (d *degradationDetector) matchesGenerationLocked(generation uint64) bool {
	return generation == d.networkGeneration.Load()
}

func (d *degradationDetector) recoveryCutoffLocked(now time.Time) time.Time {
	cutoff := now.Add(-dataplane.FreshnessWindow)
	if end := d.lastOutageEndLocked(); end.After(cutoff) {
		return end
	}
	return cutoff
}

func (d *degradationDetector) advanceNetworkLocked() time.Time {
	generation := d.networkGeneration.Add(1)
	now := time.Now()
	cut := now.Add(-reportLateness)
	d.networkChanges = slices.DeleteFunc(d.networkChanges, func(c networkChange) bool { return c.at.Before(cut) })
	d.networkChanges = append(d.networkChanges, networkChange{generation: generation, at: now})
	d.outageSince = time.Time{}
	d.book.SetOutage(false, time.Time{})
	d.book.NewEra(now)
	return now
}

func (d *degradationDetector) suspectOutageLocked(evidence time.Time) bool {
	if !d.networkUpAt.Before(evidence) || d.outageSuspectedLocked() {
		return false
	}
	d.outageSince, d.outageEvidence = time.Now(), evidence
	d.book.SetOutage(true, time.Time{})
	return true
}

func (d *degradationDetector) endOutageLocked() bool {
	if !d.outageSuspectedLocked() {
		return false
	}
	end := time.Now()
	d.pastOutages = append(d.pastOutages, timeSpan{d.outageEvidence, end})
	d.outageSince = time.Time{}
	d.book.SetOutage(false, end)
	if len(d.pastOutages) > maxPastOutages {
		d.pastOutages = d.pastOutages[1:]
	}

	return true
}

type failureAssessment struct {
	failure        windowFailure
	silent, charge bool
}

func (d *degradationDetector) observeFailureLocked(member *ledger.Member, e ledger.Event, kind adapter.UserFailureKind, stale bool) failureAssessment {
	e.Silent = kind == adapter.UserFailureNoResponse && e.Net == ledger.TCP && !d.book.Known(e.Member, ledger.TCP, e.Dest, e.Started)
	if !e.Silent {
		e.Waiting = time.Time{}
	}
	d.book.RecordFor(member, e, time.Now())
	answered, started := d.book.LastAnswer(e.Member, e.Net)
	served := started.After(e.At) || e.Silent && started.After(e.Waiting) || e.Net == ledger.UDP && answered.After(e.At)
	return failureAssessment{
		failure: windowFailure{UserFailure: adapter.UserFailure{At: e.At, Kind: kind}, net: int8(e.Net), silentFrom: e.Waiting},
		silent:  e.Silent, charge: !served && !stale,
	}
}
