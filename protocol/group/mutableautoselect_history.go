package group

import (
	"slices"
	"strconv"
	"time"

	N "github.com/sagernet/sing/common/network"

	"github.com/getlantern/lantern-box/adapter"
	"github.com/getlantern/lantern-box/protocol/group/internal/ledger"
)

type historyParams struct {
	consecutiveFailLimit    uint32
	softFailLimit           uint32
	userFailureWindow       time.Duration
	userFailureDedupeWindow time.Duration
}

func defaultHistoryParams() historyParams {
	return historyParams{
		consecutiveFailLimit:    defaultConsecutiveFailLimit,
		softFailLimit:           defaultSoftFailLimit,
		userFailureWindow:       defaultUserFailureWindow,
		userFailureDedupeWindow: defaultUserFailureDedupeWindow,
	}
}

// localHistory is guarded by its group's access mutex. Probe successes leave
// the user-failure window intact, and failures expire even on idle members.
type localHistory struct {
	// delays holds the latest nDelays successful probe delays, oldest
	// first; once delaysStale is set, the next one replaces them. Only the
	// latest is persisted.
	delays      [delaySamples]uint32
	nDelays     int
	delaysStale bool
	// rankDelay is the lower median of delays, or 0 without one. Probe noise
	// only ever adds delay, so a single slow sample, even one of two,
	// doesn't move a member's rank.
	rankDelay           uint32
	lastOutcomeAt       time.Time
	consecutiveFailures uint32
	// failureTimes holds when the latest of consecutiveFailures happened,
	// up to maxFailureTimes; failures restored from storage have none.
	// In-memory only.
	failureTimes []time.Time
	// The window counts the user-traffic failures dedupe keeps, chosen in
	// time order, that are within it. pending holds, in time order and
	// before dedupe, those seen less than windowSettle before the window
	// was last read or charged, and failures restored from storage until
	// they settle. settled holds what dedupe kept of the rest, which no
	// report can precede or withdraw; lastKept is when the latest of those
	// was seen, even once it leaves the window, and settledThrough when the
	// latest settled failure was. dedupe is the dedupe window last charged
	// with.
	pending        []windowFailure
	settled        []windowFailure
	lastKept       time.Time
	settledThrough time.Time
	dedupe         time.Duration
	// In-memory only; zero means no recovery gate.
	recoveryGateStartedAt time.Time
}

// windowFailure is a failure in a member's window, with the network it was
// charged on, or noNet for one restored from storage or charged without
// one, which no answer withdraws. A TCP one with silentFrom set, when a Silent
// failure's conn began waiting, is also withdrawn by an answer on an attempt
// begun after it.
type windowFailure struct {
	adapter.UserFailure
	net        int8
	silentFrom time.Time
}

const noNet = -1

func newLocalHistory() *localHistory { return &localHistory{} }

// recordProbeSuccess updates the probe scalars on a successful probe.
// delayMs has already been clamped to ≥1 ms by the caller so the
// "no measurement" sentinel (0) stays unambiguous.
func (h *localHistory) recordProbeSuccess(delayMs uint32, now time.Time) {
	h.recordSuccess(delayMs, now, true)
}

// recordEarlierNetworkSuccess is recordProbeSuccess for a probe started on
// an earlier network: its delay counts, but delays marked stale stay so
// until a probe on this network passes.
func (h *localHistory) recordEarlierNetworkSuccess(delayMs uint32, now time.Time) {
	h.recordSuccess(delayMs, now, false)
}

func (h *localHistory) recordSuccess(delayMs uint32, now time.Time, current bool) {
	h.addDelaySample(delayMs, current)
	h.lastOutcomeAt = now
	h.consecutiveFailures, h.failureTimes = 0, h.failureTimes[:0]
	if !h.recoveryGateStartedAt.IsZero() && now.Sub(h.recoveryGateStartedAt) >= recoveryGateMinDuration {
		h.recoveryGateStartedAt = time.Time{}
	}
}

// delaySamples is how many successful probe delays a member is ranked by.
const delaySamples = 5

// addDelaySample adds delayMs to the samples, first dropping those marked
// stale. One that isn't current is dropped itself when current ones exist;
// otherwise it joins those marked stale, and is marked stale too.
func (h *localHistory) addDelaySample(delayMs uint32, current bool) {
	switch {
	case current && h.delaysStale:
		h.nDelays, h.delaysStale = 0, false
	case !current && h.nDelays > 0 && !h.delaysStale:
		return
	case !current:
		h.delaysStale = true
	}
	if h.nDelays == delaySamples {
		copy(h.delays[:], h.delays[1:])
		h.nDelays--
	}
	h.delays[h.nDelays] = delayMs
	h.nDelays++
	sorted := h.delays
	slices.Sort(sorted[:h.nDelays])
	h.rankDelay = sorted[(h.nDelays-1)/2]
}

// latestDelay returns the latest successful probe delay, or 0 without one.
func (h *localHistory) latestDelay() uint32 {
	if h.nDelays == 0 {
		return 0
	}
	return h.delays[h.nDelays-1]
}

// staleDelays makes the next successful probe's delay replace the earlier
// ones, which were measured on another network or to another probe URL.
func (h *localHistory) staleDelays() {
	h.delaysStale = h.nDelays > 0
}

// recordProbeFailure increments the consecutive-failure counter and
// updates lastOutcomeAt. delays are NOT cleared, so a member with one
// transient failure still has a real delay to rank by.
func (h *localHistory) recordProbeFailure(now time.Time) {
	h.failureTimes = append(h.failureTimes, now)
	if len(h.failureTimes) > maxFailureTimes {
		h.failureTimes = h.failureTimes[1:]
	}
	h.consecutiveFailures++
	h.lastOutcomeAt = now
}

// recordForgivenProbeFailure records a failed probe's time without counting
// it, for a failure blamed on the device's own network.
func (h *localHistory) recordForgivenProbeFailure(now time.Time) {
	h.lastOutcomeAt = now
}

// maxFailureTimes bounds the failure times kept for forgiveness.
const maxFailureTimes = 8

// forgiveProbeFailures uncounts the consecutive probe failures blamed on the
// device's own network: those no earlier than since. Earlier ones stay,
// since its member was failing, or unlucky, before. It reports whether any
// were uncounted.
func (h *localHistory) forgiveProbeFailures(since time.Time) bool {
	before := h.consecutiveFailures
	kept := h.failureTimes[:0]
	for _, t := range h.failureTimes {
		if t.Before(since) {
			kept = append(kept, t)
		} else if h.consecutiveFailures > 0 {
			h.consecutiveFailures--
		}
	}
	h.failureTimes = kept
	return h.consecutiveFailures != before
}

func (h *localHistory) startRecoveryGate(now time.Time) {
	h.recoveryGateStartedAt = now
}

// chargeUserFailure adds failure to the window and prunes entries older than
// window in place. A data-plane stall and a dial error each count as one
// failure; hard demotion requires three in the window.
//
// dedupe collapses bursts to a single failure: the window counts a failure
// only if it came at least dedupe after the last one it counts. A single
// broken outbound with many idle conns hitting their stall timer in sequence
// would otherwise inflate the count out of proportion to the event. The
// dedupe window spans kinds so a dial error immediately followed by a stall
// on the retry counts once, matching the one-event intent. An answer on n,
// the network failure was charged on, can withdraw it.
//
// It reports whether the count went up, and whether the failures the window
// keeps changed: one seen less than dedupe before a kept failure is kept in
// its place, without raising the count.
func (h *localHistory) chargeUserFailure(failure windowFailure, window, dedupe time.Duration) (raised, changed bool) {
	h.dedupe = dedupe
	latest := failure.At
	if n := len(h.pending); n > 0 && h.pending[n-1].At.After(latest) {
		latest = h.pending[n-1].At
	}
	h.settleLocked(latest, window)
	if failure.At.Before(h.settledThrough) {
		return false, false
	}
	before := h.keptLocked(latest, window)
	i, _ := slices.BinarySearchFunc(h.pending, failure, func(a, b windowFailure) int { return a.At.Compare(b.At) })
	h.pending = slices.Insert(h.pending, i, failure)
	after := h.keptLocked(latest, window)
	return len(after) > len(before), !slices.Equal(after, before)
}

// windowSettle is how long after it was seen a failure can still be preceded
// by one charged late, or withdrawn by an answer reported late: each is
// reported at most reportLateness after it was seen, and an answer withdraws
// only failures seen less than reportLateness before it.
const windowSettle = 2 * reportLateness

// maxUserFailures bounds the pending failures, the oldest settling early
// past it: only a member charged this often within windowSettle can see a
// failure charged late dropped, or one an answer would withdraw stay.
const maxUserFailures = 256

// settleLocked settles the pending failures seen more than windowSettle
// before now, and the oldest past maxUserFailures, then drops the settled
// ones older than window at now.
func (h *localHistory) settleLocked(now time.Time, window time.Duration) {
	k := 0
	for k < len(h.pending) && (h.pending[k].At.Before(now.Add(-windowSettle)) || len(h.pending)-k > maxUserFailures) {
		f := h.pending[k]
		if h.lastKept.IsZero() || f.At.Sub(h.lastKept) >= h.dedupe {
			h.settled = append(h.settled, f)
			h.lastKept = f.At
		}
		h.settledThrough = f.At
		k++
	}
	h.pending = slices.Delete(h.pending, 0, k)
	h.settled = pruneWindow(h.settled, now, window)
}

// keptLocked returns the failures the window keeps at now, in time order.
func (h *localHistory) keptLocked(now time.Time, window time.Duration) []adapter.UserFailure {
	var kept []adapter.UserFailure
	h.forEachKeptLocked(now, window, func(f adapter.UserFailure) { kept = append(kept, f) })
	return kept
}

// forEachKeptLocked settles the window at now and calls fn with each failure
// it keeps, in time order: the settled ones, then those of pending at least
// dedupe after the last kept, if within window.
func (h *localHistory) forEachKeptLocked(now time.Time, window time.Duration, fn func(adapter.UserFailure)) {
	h.settleLocked(now, window)
	for _, f := range h.settled {
		fn(f.UserFailure)
	}
	last := h.lastKept
	for _, f := range h.pending {
		if !last.IsZero() && f.At.Sub(last) < h.dedupe {
			continue
		}
		last = f.At
		if window <= 0 || ledger.AgeWithin(now, f.At, window) {
			fn(f.UserFailure)
		}
	}
}

// withdrawServed withdraws the failures on network n that an answer on n at
// at shows the member served after: those seen less than reportLateness
// before at, as a failure can be charged no later than that and the answer would
// have kept it out, and before at on UDP, or before started, its attempt's
// start, on TCP, or with a silentFrom before started. It reports whether
// any was withdrawn.
func (h *localHistory) withdrawServed(at, started time.Time, n ledger.Net) bool {
	before := len(h.pending)
	served := started
	if n == ledger.UDP {
		served = at
	}
	from := at.Add(-reportLateness)
	h.pending = slices.DeleteFunc(h.pending, func(f windowFailure) bool {
		return f.net == int8(n) && !f.At.Before(from) &&
			(f.At.Before(served) || !f.silentFrom.IsZero() && started.After(f.silentFrom))
	})
	return len(h.pending) != before
}

// pruneWindow drops from failures, in time order, those older than window at
// now; a window of zero or less keeps them all.
func pruneWindow(failures []windowFailure, now time.Time, window time.Duration) []windowFailure {
	if window <= 0 {
		return failures
	}
	firstLive := slices.IndexFunc(failures, func(f windowFailure) bool { return ledger.AgeWithin(now, f.At, window) })
	if firstLive < 0 {
		return failures[:0]
	}
	return slices.Delete(failures, 0, firstLive)
}

// streakNetFor returns the network a member's evidence and selection on
// network are kept for: evidence on one network never moves the other's
// selection.
func streakNetFor(network string) ledger.Net {
	if network == N.NetworkUDP {
		return ledger.UDP
	}
	return ledger.TCP
}

// snapshot returns delay as the median of recent successful probes, not the
// latest one.
func (h *localHistory) snapshot(now time.Time, window time.Duration) (delay uint32, consec uint32, userFails int, gated bool) {
	h.forEachKeptLocked(now, window, func(adapter.UserFailure) { userFails++ })
	return h.rankDelay, h.consecutiveFailures, userFails, !h.recoveryGateStartedAt.IsZero()
}

// toTagHistory snapshots the localHistory into adapter.TagHistory form.
// updatedAt is a parameter so a single mutation call uses one
// timestamp across the in-memory entry and the persisted snapshot.
// HardDemoted is the intrinsic tier: selfMs/bestAltMs are zeroed so the
// switch-penalty boost can't apply, classifying the member from its own
// failure history alone.
func (h *localHistory) toTagHistory(updatedAt time.Time, p historyParams) *adapter.TagHistory {
	kept := h.keptLocked(updatedAt, p.userFailureWindow)
	hard, _, _ := demoted(h.consecutiveFailures, uint32(len(kept)), 0, 0, p)
	out := &adapter.TagHistory{
		LastSuccessDelayMs:  h.latestDelay(),
		LastOutcomeAt:       h.lastOutcomeAt,
		ConsecutiveFailures: h.consecutiveFailures,
		HardDemoted:         hard,
		UpdatedAt:           updatedAt,
	}
	out.UserFailures = kept
	return out
}

// countUserFailuresInWindow returns the number of entries whose age is
// within window without allocating.
func countUserFailuresInWindow(failures []adapter.UserFailure, now time.Time, window time.Duration) uint32 {
	if window <= 0 {
		return uint32(len(failures))
	}
	var n uint32
	for _, f := range failures {
		if ledger.AgeWithin(now, f.At, window) {
			n++
		}
	}
	return n
}

// seedExpired reports whether t, a persisted snapshot, is older than maxAge
// at now: it describes a member as it was too long ago to seed it. One with
// no UpdatedAt never is.
func seedExpired(t *adapter.TagHistory, now time.Time, maxAge time.Duration) bool {
	return !t.UpdatedAt.IsZero() && now.Sub(t.UpdatedAt) > maxAge
}

// hydrateLocalHistory rebuilds a localHistory from t, a persisted snapshot
// that isn't seedExpired.
func hydrateLocalHistory(t *adapter.TagHistory, now time.Time, window time.Duration) *localHistory {
	h := newLocalHistory()
	if t == nil {
		return h
	}
	if t.LastSuccessDelayMs > 0 {
		// It ranks the member until a live probe passes, whose delay, on
		// this network and probe endpoint, replaces it.
		h.addDelaySample(t.LastSuccessDelayMs, false)
	}
	h.lastOutcomeAt = t.LastOutcomeAt
	h.consecutiveFailures = t.ConsecutiveFailures
	for _, f := range t.UserFailures {
		h.pending = append(h.pending, windowFailure{UserFailure: f, net: noNet})
	}
	slices.SortFunc(h.pending, func(a, b windowFailure) int { return a.At.Compare(b.At) })
	h.pending = pruneWindow(h.pending, now, window)
	return h
}

// demoted scales the hard-demote threshold by switchPenaltyAltFactor
// when the best alternative is much slower than the candidate's own
// real-seeded delay: hard-demoting a fast member onto a much slower
// one is itself a cost, so it requires more evidence. boosted reports
// whether the scale was applied so callers can log the rescue.
func demoted(consec, userFailsInWindow, selfMs, bestAltMs uint32, p historyParams) (hard, soft, boosted bool) {
	limit := p.consecutiveFailLimit
	if limit > 0 && selfMs > 0 && bestAltMs > selfMs*switchPenaltyAltFactor {
		limit *= 2
		boosted = true
	}
	if limit > 0 && consec >= limit {
		return true, false, boosted
	}
	if limit > 0 && userFailsInWindow >= limit {
		return true, false, boosted
	}
	if p.softFailLimit > 0 && userFailsInWindow >= p.softFailLimit {
		return false, true, boosted
	}
	return false, false, boosted
}

// hydrateHistoryLocked seeds tag's in-memory history from its persisted
// snapshot, unless it has one already; a snapshot older than
// cfg.maxPersistedAge is deleted instead.
func (s *MutableAutoSelect) hydrateHistoryLocked(tag string) {
	if _, ok := s.histories[tag]; ok {
		return
	}
	if s.history == nil {
		return
	}
	snap := s.history.Load(tag)
	if snap == nil {
		return
	}
	now := time.Now()
	if seedExpired(snap, now, s.cfg.maxPersistedAge) {
		// Drop it from the store too so a later All() doesn't surface it.
		s.history.Delete(tag)
		return
	}
	h := hydrateLocalHistory(snap, now, s.hist.userFailureWindow)
	s.histories[tag] = h
	age := "unknown"
	if !snap.UpdatedAt.IsZero() {
		age = now.Sub(snap.UpdatedAt).Round(time.Second).String()
	}
	s.logger.Debug("history seed: tag=" + tag + " delay=" + delayText(snap.LastSuccessDelayMs) +
		" consecutive_failures=" + strconv.FormatUint(uint64(snap.ConsecutiveFailures), 10) +
		" user_failures=" + strconv.Itoa(len(h.pending)) + " age=" + age)
}

// delayText is a delay in milliseconds for a log line, where 0 means never
// measured.
func delayText(ms uint32) string {
	if ms == 0 {
		return "unmeasured"
	}
	return strconv.FormatUint(uint64(ms), 10) + "ms"
}

// historyForLocked returns the history for tag, creating an empty one if
// none exists. Use only on the write path; read-only callers must use
// peekHistoryLocked so ranking a never-probed tag doesn't litter the map.
func (s *MutableAutoSelect) historyForLocked(tag string) *localHistory {
	h, ok := s.histories[tag]
	if !ok {
		h = newLocalHistory()
		s.histories[tag] = h
	}
	return h
}

func (s *MutableAutoSelect) peekHistoryLocked(tag string) (*localHistory, bool) {
	h, ok := s.histories[tag]
	return h, ok
}

// mutateHistoryLocked applies fn to tag's history and persists the result
// when fn reports a change.
func (s *MutableAutoSelect) mutateHistoryLocked(tag string, fn func(*localHistory, time.Time) bool) bool {
	h := s.historyForLocked(tag)
	now := time.Now()
	if !fn(h, now) {
		return false
	}
	if s.history != nil {
		s.history.Store(tag, h.toTagHistory(now, s.hist))
	}
	return true
}
