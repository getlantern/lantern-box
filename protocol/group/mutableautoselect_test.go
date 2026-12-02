package group

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	sbAdapter "github.com/sagernet/sing-box/adapter"
	C "github.com/sagernet/sing-box/constant"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing/common/buf"
	"github.com/sagernet/sing/common/bufio"
	"github.com/sagernet/sing/common/metadata"
	"github.com/sagernet/sing/service"
	"github.com/sagernet/sing/service/pause"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/getlantern/lantern-box/adapter"
	lConst "github.com/getlantern/lantern-box/constant"
	"github.com/getlantern/lantern-box/option"
	"github.com/getlantern/lantern-box/protocol/group/internal/ledger"
)

// Type returns m.typeName so tests can drive behaviorFor branches
// (excluded, last resort). Empty typeName keeps the default.
func (m *mockOutbound) Type() string { return m.typeName }

// newTestMUR builds a minimal MutableAutoSelect populated with the given
// tags backed by mockOutbounds. Members are pre-loaded so callers don't
// need an outboundMgr; the bg loop is not started.
func newTestMUR(t *testing.T, tags ...string) (*MutableAutoSelect, map[string]*mockOutbound) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	s := &MutableAutoSelect{
		ctx:          ctx,
		cancel:       cancel,
		logger:       log.NewNOPFactory().Logger(),
		tags:         append([]string(nil), tags...),
		urlOverrides: map[string]string{},
		histories:    map[string]*localHistory{},
		cfg: mutableAutoSelectConfig{
			switchTolerance:                50 * time.Millisecond,
			activeInterval:                 time.Hour,
			idleThreshold:                  10 * time.Minute,
			ladderTotalBudget:              100 * time.Millisecond,
			confirmedFailureSwitchCooldown: defaultConfirmedFailureSwitchCooldown,
			dataPlaneIdle:                  time.Hour,
			demoteOnlySelected:             true,
			maxPersistedAge:                defaultMaxPersistedAge,
			probeConcurrency:               defaultProbeConcurrency,
		},
		hist:         defaultHistoryParams(),
		history:      adapter.NewAutoSelectHistoryStorage(),
		exhaustionCh: make(chan struct{}, 1),
	}
	s.initProbeState()
	t.Cleanup(func() { s.Close() })
	obs := make(map[string]*mockOutbound, len(tags))
	for _, tag := range tags {
		ob := &mockOutbound{tag: tag}
		obs[tag] = ob
		s.members.Store(tag, sbAdapter.Outbound(ob))
		s.addProbeMemberLocked(tag)
	}
	return s, obs
}

// recordSuccess writes a single fresh probe success to a member's
// history, returning the timestamp so callers can compute a cycleStart
// that includes (or excludes) the entry.
func recordSuccess(s *MutableAutoSelect, tag string, delay uint32) time.Time {
	now := time.Now()
	h := s.historyForLocked(tag)
	h.recordProbeSuccess(delay, now)
	return now
}

func TestPruneWindow(t *testing.T) {
	now := time.Now()
	tests := []struct {
		name   string
		in     []time.Time
		window time.Duration
		want   int
	}{
		{"empty", nil, time.Minute, 0},
		{"all in window", []time.Time{now.Add(-2 * time.Minute), now.Add(-1 * time.Minute)}, 5 * time.Minute, 2},
		{"some aged out", []time.Time{now.Add(-10 * time.Minute), now.Add(-1 * time.Minute)}, 5 * time.Minute, 1},
		{"future-stamped clamps age to 0", []time.Time{now.Add(time.Hour)}, 5 * time.Minute, 1},
		{"all aged out", []time.Time{now.Add(-10 * time.Minute)}, 5 * time.Minute, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in := make([]windowFailure, len(tt.in))
			for i, at := range tt.in {
				in[i] = windowFailure{UserFailure: adapter.UserFailure{At: at, Kind: adapter.UserFailureStall}, net: noNet}
			}
			got := pruneWindow(in, now, tt.window)
			assert.Len(t, got, tt.want)
		})
	}
}

func TestDemoted(t *testing.T) {
	p := defaultHistoryParams()
	tests := []struct {
		name      string
		consec    uint32
		userFails uint32
		wantHard  bool
		wantSoft  bool
	}{
		{"clean", 0, 0, false, false},
		{"consecutive at limit", p.consecutiveFailLimit, 0, true, false},
		{"consecutive below limit", p.consecutiveFailLimit - 1, 0, false, false},
		{"user failures at hard limit", 0, p.consecutiveFailLimit, true, false},
		{"user failures at soft limit", 0, p.softFailLimit, false, true},
		{"one user failure stays clean", 0, 1, false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Use selfMs=0 so the switch-penalty boost can't apply.
			hard, soft, _ := demoted(tt.consec, tt.userFails, 0, 0, p)
			assert.Equal(t, tt.wantHard, hard, "hard")
			assert.Equal(t, tt.wantSoft, soft, "soft")
		})
	}
}

func TestDemoted_SwitchPenaltyBoost(t *testing.T) {
	p := defaultHistoryParams()
	require.Equal(t, uint32(3), p.consecutiveFailLimit, "test assumes default limit of 3")

	// Without a faster self or a much slower alternative, the boost
	// doesn't apply and the rule trips at the base limit.
	hard, _, boosted := demoted(3, 0, 100, 150, p)
	assert.True(t, hard, "alt within latency factor must not boost")
	assert.False(t, boosted)

	// With a much slower alternative, the limit doubles. Three failures
	// no longer trip the rule; six do. consec-only failures don't flip
	// to soft (soft is reserved for user-traffic-side failures), so the
	// rescued state is fully clean.
	hard, soft, boosted := demoted(3, 0, 100, 990, p)
	assert.False(t, hard, "boosted limit must hold at 3 failures")
	assert.False(t, soft, "consec-only failures rescued by boost stay clean")
	assert.True(t, boosted, "boost flag must announce the rescue")

	hard, _, boosted = demoted(6, 0, 100, 990, p)
	assert.True(t, hard, "boosted limit must trip at 2x base")
	assert.True(t, boosted)

	// selfMs==0 (unknown delay) disables the boost.
	hard, _, boosted = demoted(3, 0, 0, 990, p)
	assert.True(t, hard, "unknown self-delay must not boost")
	assert.False(t, boosted)

	// User-failures path is also doubled.
	hard, _, boosted = demoted(0, 3, 100, 990, p)
	assert.False(t, hard, "user_failures path must also be boosted")
	assert.True(t, boosted)
	hard, _, _ = demoted(0, 6, 100, 990, p)
	assert.True(t, hard, "boosted user_failures must still trip at 2x base")
}

func TestLocalHistory_ConsecutiveFailuresResetOnSuccess(t *testing.T) {
	h := newLocalHistory()
	now := time.Now()
	h.recordProbeFailure(now)
	h.recordProbeFailure(now.Add(time.Second))
	_, consec, _, _ := h.snapshot(now, time.Hour)
	assert.Equal(t, uint32(2), consec, "two failures should accumulate")
	h.recordProbeSuccess(100, now.Add(2*time.Second))
	_, consec, _, _ = h.snapshot(now, time.Hour)
	assert.Equal(t, uint32(0), consec, "success should reset consecutive failures")
}

func TestLocalHistory_FailureDoesNotClearLastSuccessDelay(t *testing.T) {
	// A member with one transient failure must still have a real delay
	// measurement to rank by; the failure shows up in consecutive_failures
	// rather than by erasing the delay.
	h := newLocalHistory()
	now := time.Now()
	h.recordProbeSuccess(150, now)
	h.recordProbeFailure(now.Add(time.Second))
	lastDelay, consec, _, _ := h.snapshot(now, time.Hour)
	assert.Equal(t, uint32(150), lastDelay, "lastSuccessDelay must survive a subsequent failure")
	assert.Equal(t, uint32(1), consec, "consecutive failures bump")
}

func TestToTagHistory_HardDemoted(t *testing.T) {
	p := defaultHistoryParams()
	now := time.Now()

	assert.False(t, newLocalHistory().toTagHistory(now, p).HardDemoted,
		"fresh history is not hard demoted")

	// Failures are injected in the recent past so the snapshot's updatedAt
	// (now) is >= every recorded outcome, as it is in real usage where a
	// mutation and its persisted snapshot share one timestamp.

	// Consecutive probe failures at the limit are hard even alongside a
	// healthy prior success delay: toTagHistory zeroes selfMs/bestAltMs,
	// so the switch-penalty boost can never rescue the persisted tier.
	consecHard := newLocalHistory()
	consecHard.recordProbeSuccess(10, now.Add(-time.Hour))
	for i := uint32(0); i < p.consecutiveFailLimit; i++ {
		consecHard.recordProbeFailure(now.Add(-time.Duration(i) * time.Second))
	}
	got := consecHard.toTagHistory(now, p)
	assert.True(t, got.HardDemoted, "consecutive failures at limit are hard demoted")
	assert.Equal(t, uint32(10), got.LastSuccessDelayMs, "a fast prior success must not clear the tier")

	// User-traffic failures past the soft limit but below the hard limit
	// are not hard demoted.
	soft := newLocalHistory()
	for i := uint32(0); i < p.softFailLimit; i++ {
		soft.addUserFailure(adapter.UserFailure{At: now.Add(-time.Duration(i) * time.Second), Kind: adapter.UserFailureStall}, ledger.TCP, p.userFailureWindow, 0)
	}
	assert.False(t, soft.toTagHistory(now, p).HardDemoted,
		"user failures below the hard limit are not hard demoted")

	userHard := newLocalHistory()
	for i := uint32(0); i < p.consecutiveFailLimit; i++ {
		userHard.addUserFailure(adapter.UserFailure{At: now.Add(-time.Duration(i) * time.Second), Kind: adapter.UserFailureStall}, ledger.TCP, p.userFailureWindow, 0)
	}
	assert.True(t, userHard.toTagHistory(now, p).HardDemoted,
		"user failures at the hard limit are hard demoted")
}

func TestLocalHistory_UserFailuresIndependentOfProbeOutcomes(t *testing.T) {
	// A probe success must not clear user failures: probe and user
	// destinations live behind different classifiers, and a censor that
	// lets the probe through while dropping user traffic must not be
	// laundered to clean by a passing probe.
	h := newLocalHistory()
	now := time.Now()
	h.addUserFailure(adapter.UserFailure{At: now, Kind: adapter.UserFailureStall}, ledger.TCP, 5*time.Minute, 0)
	h.addUserFailure(adapter.UserFailure{At: now.Add(time.Second), Kind: adapter.UserFailureStall}, ledger.TCP, 5*time.Minute, 0)
	assert.Equal(t, uint32(2), h.userFailureCount(now.Add(2*time.Second), 5*time.Minute))
	h.recordProbeSuccess(100, now.Add(3*time.Second))
	assert.Equal(t, uint32(2), h.userFailureCount(now.Add(4*time.Second), 5*time.Minute),
		"probe success must NOT clear the user-failure window")
}

func TestLocalHistory_UserFailuresAgeOut(t *testing.T) {
	// Failures age out of the window naturally — no explicit reset
	// path. A member that recovers self-clears in one userFailureWindow
	// regardless of whether traffic gets routed through it.
	h := newLocalHistory()
	now := time.Now()
	h.addUserFailure(adapter.UserFailure{At: now, Kind: adapter.UserFailureStall}, ledger.TCP, 5*time.Minute, 0)
	h.addUserFailure(adapter.UserFailure{At: now.Add(time.Minute), Kind: adapter.UserFailureStall}, ledger.TCP, 5*time.Minute, 0)
	assert.Equal(t, uint32(2), h.userFailureCount(now.Add(time.Minute), 5*time.Minute))
	// Six minutes later, both are stale.
	assert.Equal(t, uint32(0), h.userFailureCount(now.Add(6*time.Minute), 5*time.Minute),
		"failures must age out of the window without an explicit reset")
}

// addUserFailure is chargeUserFailure reporting only whether the count went
// up.
func (h *localHistory) addUserFailure(f adapter.UserFailure, n ledger.Net, window, dedupe time.Duration) bool {
	raised, _ := h.chargeUserFailure(windowFailure{UserFailure: f, net: int8(n)}, window, dedupe)
	return raised
}

func TestLocalHistory_AddUserFailureDedupesBurst(t *testing.T) {
	// A single broken outbound with many orphaned conns hitting their
	// stall timer in sequence would otherwise inflate the count out of
	// proportion to the event. The dedupe window collapses bursts to
	// one failure.
	h := newLocalHistory()
	now := time.Now()
	dedupe := 30 * time.Second

	require.True(t, h.addUserFailure(adapter.UserFailure{At: now, Kind: adapter.UserFailureStall}, ledger.TCP, 5*time.Minute, dedupe), "first failure must record")
	require.False(t, h.addUserFailure(adapter.UserFailure{At: now.Add(time.Second), Kind: adapter.UserFailureStall}, ledger.TCP, 5*time.Minute, dedupe), "burst within dedupe must drop")
	require.False(t, h.addUserFailure(adapter.UserFailure{At: now.Add(29 * time.Second), Kind: adapter.UserFailureStall}, ledger.TCP, 5*time.Minute, dedupe), "still within dedupe must drop")
	assert.Equal(t, uint32(1), h.userFailureCount(now.Add(30*time.Second), 5*time.Minute), "burst collapsed to one")

	require.True(t, h.addUserFailure(adapter.UserFailure{At: now.Add(30 * time.Second), Kind: adapter.UserFailureStall}, ledger.TCP, 5*time.Minute, dedupe), "at-or-past dedupe must record")
	assert.Equal(t, uint32(2), h.userFailureCount(now.Add(30*time.Second), 5*time.Minute))
}

func TestHydrateLocalHistory_DropsAgedUserFailures(t *testing.T) {
	now := time.Now()
	persisted := &adapter.TagHistory{
		LastSuccessDelayMs: 120,
		LastOutcomeAt:      now.Add(-time.Minute),
		UserFailures: []adapter.UserFailure{
			{At: now.Add(-30 * time.Minute), Kind: adapter.UserFailureDial}, // outside 5-min window
			{At: now.Add(-1 * time.Minute), Kind: adapter.UserFailureStall}, // inside window
		},
		UpdatedAt: now.Add(-time.Minute),
	}
	h := hydrateLocalHistory(persisted, now, 5*time.Minute)
	lastDelay, _, userFails, _ := h.snapshot(now, 5*time.Minute)
	assert.Equal(t, uint32(120), lastDelay)
	assert.Equal(t, 1, userFails, "stale user-failure timestamp must be dropped on hydrate")
}

// A member with no live history ranks by its stored seed: the seed's failures
// within the user-failure window demote it, as a live window's would.
func TestRank_MemberWithoutHistoryRanksByItsStoredFailures(t *testing.T) {
	for _, tc := range []struct {
		inWindow int
		want     demoteLevel
	}{
		{2, demoteSoft},
		{3, demoteHard},
	} {
		t.Run(fmt.Sprint(tc.inWindow, " in the window"), func(t *testing.T) {
			s, _ := newTestMUR(t, "a", "b")
			now := time.Now()
			// Each a dedupe window apart, and one aged out of the window.
			failures := []adapter.UserFailure{{At: now.Add(-s.hist.userFailureWindow - time.Minute), Kind: adapter.UserFailureReset}}
			for i := range tc.inWindow {
				failures = append(failures, adapter.UserFailure{
					At: now.Add(-time.Duration(tc.inWindow-i) * s.hist.userFailureDedupeWindow), Kind: adapter.UserFailureReset})
			}
			s.history.Store("a", &adapter.TagHistory{LastSuccessDelayMs: 100, UserFailures: failures, UpdatedAt: now})
			recordSuccess(s, "b", 105)
			assert.Equal(t, tc.want, rankOf(s, "a"))
		})
	}
}

func TestBehaviorFor_Timeouts(t *testing.T) {
	assert.Equal(t, 10*time.Second, behaviorFor(lConst.TypeOutline).probeTimeout)
	assert.Equal(t, 60*time.Second, behaviorFor(lConst.TypeUnbounded).probeTimeout)

	// A probe downloads the whole bandit probe body, so no protocol may get
	// less than defaultProbeTimeout to do it in.
	for _, typeName := range []string{
		lConst.TypeALGeneva, lConst.TypeAmnezia, C.TypeHTTP, C.TypeHysteria, C.TypeHysteria2,
		lConst.TypeHysteria2X, lConst.TypeOutline, lConst.TypeReflex, lConst.TypeSamizdat,
		C.TypeShadowsocks, C.TypeShadowTLS, C.TypeSOCKS, C.TypeSSH, C.TypeTrojan, C.TypeTUIC,
		lConst.TypeUnbounded, C.TypeVLESS, C.TypeVMess, C.TypeWireGuard, "unknown-type",
	} {
		assert.GreaterOrEqualf(t, behaviorFor(typeName).probeTimeout, defaultProbeTimeout,
			"behaviorFor(%q).probeTimeout", typeName)
	}
}

func TestBehaviorFor_TorIsExcluded(t *testing.T) {
	assert.True(t, behaviorFor(C.TypeTor).excludeFromPool)
	assert.False(t, behaviorFor(C.TypeTor).lastResort)
}

func TestBehaviorFor_UnboundedIsLastResort(t *testing.T) {
	beh := behaviorFor(lConst.TypeUnbounded)
	assert.True(t, beh.lastResort)
	assert.False(t, beh.excludeFromPool, "unbounded must stay a candidate so it can carry traffic when nothing else works")
	assert.Equal(t, 60*time.Second, beh.probeTimeout)
}

func TestRank_SwitchPenaltyOnlyAppliesToMeasured(t *testing.T) {
	// An unmeasured candidate (no probe yet) must never be boosted: its
	// delay is the 0 "no data" sentinel, so comparing it with its peers'
	// best would double the limit off a 0-vs-real comparison.
	s, _ := newTestMUR(t, "fast-real", "unknown-mid", "slow-real")
	recordSuccess(s, "fast-real", 100) // 100ms — fastest, would be boosted
	recordSuccess(s, "slow-real", 990) // 990ms — the much-slower alternative
	// "unknown-mid" intentionally has no probe success, so it is unmeasured.

	// Three user-failures on each — enough to trip the base limit.
	addUserFailureN(s, "fast-real", int(s.hist.consecutiveFailLimit))
	addUserFailureN(s, "unknown-mid", int(s.hist.consecutiveFailLimit))

	s.access.Lock()
	ranked := s.rankLocked(time.Now())
	s.access.Unlock()

	var fast, unknown rankedCandidate
	for _, c := range ranked {
		switch c.tag {
		case "fast-real":
			fast = c
		case "unknown-mid":
			unknown = c
		}
	}
	require.NotEmpty(t, fast.tag, "fast-real must appear in rank")
	require.NotEmpty(t, unknown.tag, "unknown-mid must appear in rank")

	assert.Equal(t, demoteSoft, fast.demote,
		"fast-real should be rescued from hard-demote (best alt 990ms is >3x its 100ms)")
	assert.Equal(t, demoteHard, unknown.demote,
		"unknown-mid must not be rescued — its 0ms self-delay is a sentinel, not a measurement")
}

// userFailures copies a member's user-failure window under the history's
// lock. Tests avoid direct localHistory reads because probe goroutines mutate
// entries through locked methods.
func userFailures(s *MutableAutoSelect, tag string) ([]adapter.UserFailure, bool) {
	s.access.Lock()
	h, ok := s.peekHistoryLocked(tag)
	s.access.Unlock()
	if !ok {
		return nil, false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.settleLocked(time.Now(), s.hist.userFailureWindow)
	var uf []adapter.UserFailure
	for _, f := range slices.Concat(h.settled, pruneWindow(slices.Clone(h.pending), time.Now(), s.hist.userFailureWindow)) {
		uf = append(uf, f.UserFailure)
	}
	return uf, true
}

// addUserFailureN appends n failures to tag's history with dedupe disabled.
func addUserFailureN(s *MutableAutoSelect, tag string, n int) {
	s.access.Lock()
	defer s.access.Unlock()
	h := s.historyForLocked(tag)
	now := time.Now()
	for i := 0; i < n; i++ {
		h.addUserFailure(adapter.UserFailure{At: now.Add(time.Duration(i) * time.Millisecond), Kind: adapter.UserFailureStall}, ledger.TCP, s.hist.userFailureWindow, 0)
	}
}

func TestSelectOutbound_ThreeTierFallback(t *testing.T) {
	tests := []struct {
		name    string
		setup   func(s *MutableAutoSelect)
		wantTag string
	}{
		{
			name: "soft-demoted loses to clean peer",
			setup: func(s *MutableAutoSelect) {
				recordSuccess(s, "a", 100)
				recordSuccess(s, "b", 200)
				addUserFailureN(s, "a", int(s.hist.softFailLimit))
			},
			wantTag: "b",
		},
		{
			name: "soft-only pool returns the soft member",
			setup: func(s *MutableAutoSelect) {
				addUserFailureN(s, "a", int(s.hist.softFailLimit))
				addUserFailureN(s, "b", int(s.hist.softFailLimit))
			},
			wantTag: "a",
		},
		{
			name: "all-hard falls through to lowest-delay hard",
			setup: func(s *MutableAutoSelect) {
				recordSuccess(s, "a", 100)
				recordSuccess(s, "b", 200)
				addUserFailureN(s, "a", int(s.hist.consecutiveFailLimit))
				addUserFailureN(s, "b", int(s.hist.consecutiveFailLimit))
			},
			wantTag: "a",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, _ := newTestMUR(t, "a", "b")
			tt.setup(s)
			got, _, err := s.selectOutbound("tcp", "")
			require.NoError(t, err)
			require.NotNil(t, got)
			assert.Equal(t, tt.wantTag, got.Tag())
		})
	}
}

func TestSelectOutbound_SwitchTolerance(t *testing.T) {
	tests := []struct {
		name       string
		alphaDelay uint32
		betaDelay  uint32
		percent    uint32
		want       string
		commentary string
	}{
		{"sticky kept within tolerance", 100, 80, 0, "alpha", "80+50 > 100 → keep alpha"},
		{"switches when beats tolerance", 100, 40, 0, "beta", "40+50 <= 100 → switch"},
		{"sticky kept within percent", 1000, 750, 30, "alpha", "250 < 30% of 1000 → keep alpha"},
		{"switches when beats both", 1000, 650, 30, "beta", "350 >= 50 and >= 30% of 1000 → switch"},
		{"sticky kept within ms despite percent", 100, 60, 30, "alpha", "40 >= 30% of 100 but < 50 → keep alpha"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, _ := newTestMUR(t, "alpha", "beta")
			s.cfg.switchTolerancePercent = tt.percent
			recordSuccess(s, "alpha", tt.alphaDelay)
			recordSuccess(s, "beta", tt.betaDelay)
			s.selections[ledger.TCP].tag.Store("alpha")
			got, _, err := s.selectOutbound("tcp", "")
			require.NoError(t, err)
			require.NotNil(t, got)
			assert.Equal(t, tt.want, got.Tag(), tt.commentary)
		})
	}
}

func TestSelectOutbound_ForcedSwitchWhenStickyNotInPool(t *testing.T) {
	s, _ := newTestMUR(t, "alpha", "beta")
	recordSuccess(s, "beta", 120)
	addUserFailureN(s, "alpha", int(s.hist.consecutiveFailLimit))
	s.selections[ledger.TCP].tag.Store("alpha")

	got, _, err := s.selectOutbound("tcp", "")
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, "beta", got.Tag(),
		"sticky alpha demoted to hard tier; clean beta wins the forced switch")
}

func TestSelectOutbound_RecordsStickyAfterPick(t *testing.T) {
	s, _ := newTestMUR(t, "a")
	recordSuccess(s, "a", 50)
	_, _, err := s.selectOutbound("tcp", "")
	require.NoError(t, err)
	assert.Equal(t, "a", loadString(&s.selections[ledger.TCP].tag))
}

func TestSelectOutboundExcluding_SkipsTargetAndDoesNotMutateSticky(t *testing.T) {
	s, _ := newTestMUR(t, "a", "b")
	recordSuccess(s, "a", 30)
	recordSuccess(s, "b", 50)
	s.selections[ledger.TCP].tag.Store("a")

	got, _, err := s.selectOutbound("tcp", "a")
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, "b", got.Tag(), "fast-failover must skip the excluded tag")
	assert.Equal(t, "a", loadString(&s.selections[ledger.TCP].tag),
		"a fast-failover pick must not poison the sticky tag")
}

func TestSelectOutboundExcluding_NoAlternateReturnsError(t *testing.T) {
	s, _ := newTestMUR(t, "a")
	recordSuccess(s, "a", 50)
	got, _, err := s.selectOutbound("tcp", "a")
	assert.Error(t, err)
	assert.Nil(t, got)
}

func TestPeekHistoryLocked_DoesNotCreateEntry(t *testing.T) {
	s, _ := newTestMUR(t, "a")
	_, ok := s.peekHistoryLocked("a")
	assert.False(t, ok)
	_, present := s.histories["a"]
	assert.False(t, present, "peek leaked an empty history entry into the map")
}

func TestRemove_PreservesTagOrder(t *testing.T) {
	s, _ := newTestMUR(t, "a", "b", "c", "d")
	n, err := s.Remove("b")
	require.NoError(t, err)
	require.Equal(t, 1, n)
	assert.Equal(t, []string{"a", "c", "d"}, s.All())
}

func TestAdd_DoesNotDuplicateAlreadyListedTag(t *testing.T) {
	s, _ := newTestMUR(t, "a")
	mgr := &mockOutboundManager{outbounds: map[string]sbAdapter.Outbound{
		"a": &mockOutbound{tag: "a"},
	}}
	s.outboundMgr = mgr
	s.members.Delete("a")
	n, err := s.Add("a")
	require.NoError(t, err)
	require.Equal(t, 1, n)
	assert.Equal(t, []string{"a"}, s.All())
}

func TestRemove_DeletesURLOverride(t *testing.T) {
	s, _ := newTestMUR(t, "a", "b")
	withPauseManager(s).NetworkPause()
	s.SetURLOverrides(map[string]string{"a": "https://override.example/a", "b": "https://override.example/b"})

	n, err := s.Remove("a")
	require.NoError(t, err)
	require.Equal(t, 1, n)
	assert.Equal(t, map[string]string{"b": "https://override.example/b"}, s.urlOverrides)
}

func TestSetURLOverrides_KeepsSelectionOffFailedMember(t *testing.T) {
	s, _ := newTestMUR(t, "a", "b")
	pm := withPauseManager(s)
	s.urlOverrides = map[string]string{"a": "https://override.example/a?token=1", "b": "https://override.example/b?token=1"}
	recordSuccess(s, "a", 100)
	recordSuccess(s, "b", 200)
	s.hist.userFailureDedupeWindow = 0
	for range s.hist.consecutiveFailLimit {
		s.recordUserFailure(s.originAt("a", s.networkGeneration.Load()), adapter.UserFailureNoResponse, time.Time{}, "tcp", nil)
	}
	// Paused after the failures, which a paused network doesn't charge.
	pm.NetworkPause()
	o, _, err := s.selectOutbound("tcp", "")
	require.NoError(t, err)
	require.Equal(t, "b", o.Tag())

	s.SetURLOverrides(map[string]string{"a": "https://override.example/a?token=2", "b": "https://override.example/b?token=2"})
	// The refresh's re-probe passes even though a's user traffic fails.
	seedProbe(s, "a", true, 10)
	seedProbe(s, "b", true, 500)

	o, _, err = s.selectOutbound("tcp", "")
	require.NoError(t, err)
	assert.Equal(t, "b", o.Tag(), "a config refresh must not restore a hard-demoted member")
}

type stallConn struct{ net.Conn }

func (stallConn) Read(p []byte) (int, error)       { return 0, errors.New("idle") }
func (stallConn) Write(p []byte) (int, error)      { return 0, errors.New("idle") }
func (stallConn) Close() error                     { return nil }
func (stallConn) LocalAddr() net.Addr              { return nil }
func (stallConn) RemoteAddr() net.Addr             { return nil }
func (stallConn) SetDeadline(time.Time) error      { return nil }
func (stallConn) SetReadDeadline(time.Time) error  { return nil }
func (stallConn) SetWriteDeadline(time.Time) error { return nil }

func TestDataPlaneStream_StallSuppressedUntilProven(t *testing.T) {
	// A handshake-only conn that never delivers payload is "established
	// but inactive" — the stall timer fires but onStall is suppressed
	// because provedReadBytes hasn't been crossed.
	var calls atomic.Uint32
	const provedReadBytes = 100
	d := newDataPlaneStream(stallConn{}, 10*time.Millisecond, provedReadBytes,
		dataPlaneHooks{onFailure: func(adapter.UserFailureKind, error) { calls.Add(1) }})
	defer d.Close()
	time.Sleep(50 * time.Millisecond)
	assert.Equal(t, uint32(0), calls.Load(),
		"unproven conn going idle is not a stall")
}

func TestDataPlaneStream_StallFiresAfterProven(t *testing.T) {
	// Once cumulative Read bytes cross provedReadBytes AND the most recent
	// IO was at least dataPlaneStallMinUnanswered unanswered bytes of
	// Writes, the next idle window fires onStall exactly once.
	var calls atomic.Uint32
	const provedReadBytes = 50
	d := newDataPlaneStream(echoConn{}, 30*time.Millisecond, provedReadBytes,
		dataPlaneHooks{onFailure: func(adapter.UserFailureKind, error) { calls.Add(1) }})
	defer d.Close()

	// Drive enough Read bytes to prove the conn.
	_, err := d.Read(make([]byte, provedReadBytes))
	require.NoError(t, err, "Read should succeed on echoConn")

	require.True(t, d.proven.Load(), "Read should have proven the conn")

	// Drive a Write so the watchdog sees "we sent bytes, no response."
	_, err = d.Write(make([]byte, dataPlaneStallMinUnanswered))
	require.NoError(t, err, "Write should succeed on echoConn")

	require.True(t, d.snapshotIO().lastWasWrite, "Write should set the last-was-write gate")
	// Wait past the idle window.
	require.Eventually(t, func() bool { return calls.Load() == 1 },
		time.Second, 5*time.Millisecond, "proven stall should have fired by now")

	d.fireStall()
	assert.Equal(t, uint32(1), calls.Load(), "fired CAS should suppress duplicate fires")
}

func TestDataPlaneStream_StallSuppressedOnReadOnlyIdle(t *testing.T) {
	// A proven conn whose last IO was a Read is user-idle, not broken:
	// the response arrived and the user stopped sending. Suppress the
	// stall to avoid demoting a healthy outbound on a quiet HTTPS
	// keep-alive.
	var calls atomic.Uint32
	const provedReadBytes = 50
	d := newDataPlaneStream(echoConn{}, 30*time.Millisecond, provedReadBytes,
		dataPlaneHooks{onFailure: func(adapter.UserFailureKind, error) { calls.Add(1) }})
	defer d.Close()

	_, err := d.Read(make([]byte, provedReadBytes))
	require.NoError(t, err, "Read should succeed on echoConn")

	require.True(t, d.proven.Load(), "Read should have proven the conn")
	require.False(t, d.snapshotIO().lastWasWrite, "Read-only conn must not set the last-was-write gate")
	time.Sleep(80 * time.Millisecond)
	assert.Equal(t, uint32(0), calls.Load(),
		"proven conn with read-only history must not fire stall")
}

func TestDataPlaneStream_CloseIsIdempotent(t *testing.T) {
	d := newDataPlaneStream(stallConn{}, time.Hour, 0, dataPlaneHooks{})
	require.NoError(t, d.Close())
	assert.NoError(t, d.Close(), "second Close should be a no-op")
}

func TestDataPlaneStream_NoStallAfterClose(t *testing.T) {
	var calls atomic.Uint32
	d := newDataPlaneStream(stallConn{}, time.Hour, 0, dataPlaneHooks{onFailure: func(adapter.UserFailureKind, error) { calls.Add(1) }})
	d.proven.Store(true)                              // simulate a proven conn so fireStall isn't gated on the proven check
	d.noteIO(dataPlaneStallMinUnanswered, nil, false) // ...nor on the unanswered-bytes gate
	d.Close()
	d.fireStall()
	assert.Equal(t, uint32(0), calls.Load(), "no stall callbacks must fire after Close")
}

func TestDataPlanePacket_NoStallAfterClose(t *testing.T) {
	var calls atomic.Uint32
	d := newDataPlanePacket(stallPacketConn{}, time.Hour, 0, dataPlaneHooks{onFailure: func(adapter.UserFailureKind, error) { calls.Add(1) }})
	d.proven.Store(true)
	d.noteIO(dataPlaneStallMinUnanswered, nil, false)
	d.Close()
	d.fireStall()
	assert.Equal(t, uint32(0), calls.Load(), "no stall callbacks must fire after Close")
}

type stallPacketConn struct{ net.PacketConn }

func (stallPacketConn) ReadFrom(p []byte) (int, net.Addr, error) {
	return 0, nil, errors.New("idle")
}
func (stallPacketConn) WriteTo(p []byte, _ net.Addr) (int, error) { return 0, errors.New("idle") }
func (stallPacketConn) Close() error                              { return nil }
func (stallPacketConn) LocalAddr() net.Addr                       { return nil }
func (stallPacketConn) SetDeadline(time.Time) error               { return nil }
func (stallPacketConn) SetReadDeadline(time.Time) error           { return nil }
func (stallPacketConn) SetWriteDeadline(time.Time) error          { return nil }

func TestFullProbe_DoesNotSignalExhaustionWhenClosed(t *testing.T) {
	for name, run := range map[string]func(*MutableAutoSelect){
		"ladder":           func(s *MutableAutoSelect) { s.runLadder("", s.networkGeneration.Load()) },
		"background cycle": (*MutableAutoSelect).runProbeCycle,
	} {
		t.Run(name, func(t *testing.T) {
			s, _ := newTestMUR(t, "a")
			s.cancel()
			run(s)
			assert.False(t, exhausted(s), "closed group must not emit exhaustion")
		})
	}
}
func TestRecordProbeOutcome_Persists(t *testing.T) {
	tests := []struct {
		name        string
		success     bool
		delayMs     uint32
		wantDelayMs uint32
		wantConsec  uint32
	}{
		{"success records delay and zeroes consecutive", true, 123, 123, 0},
		{"failure increments consecutive, preserves delay", false, 0, 0, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, _ := newTestMUR(t, "a")
			seedProbe(s, "a", tt.success, tt.delayMs)
			got := s.history.Load("a")
			require.NotNil(t, got)
			assert.Equal(t, tt.wantDelayMs, got.LastSuccessDelayMs)
			assert.Equal(t, tt.wantConsec, got.ConsecutiveFailures)
		})
	}
}

func TestAutoSelectHistoryStorage_StoreAfterCloseDoesNotPanic(t *testing.T) {
	store := adapter.NewAutoSelectHistoryStorage()
	require.NoError(t, store.Close())
	assert.NotPanics(t, func() {
		store.Store("a", &adapter.TagHistory{UpdatedAt: time.Now()})
		store.Delete("a")
	})
	assert.Nil(t, store.Load("a"))
}

func TestLateProbeAfterRemoveRecordsNothing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newSchedulerTest(t, "a")
		seedProbe(s, "a", true, 100)
		release := make(chan struct{})
		obs["a"].dial = func(context.Context) (net.Conn, error) {
			<-release
			return probeResponderConn(), nil
		}
		requestTestProbes(s, []string{"a"}, probeForced)
		synctest.Wait()
		_, err := s.Remove("a")
		require.NoError(t, err)
		require.Nil(t, s.history.Load("a"))

		close(release)
		synctest.Wait()
		s.access.Lock()
		_, exists := s.peekHistoryLocked("a")
		s.access.Unlock()
		assert.False(t, exists, "a probe that outlives Remove must not bring back history")
		assert.Nil(t, s.history.Load("a"))
	})
}

func TestRecordUserFailure_AppendsAndBoundedByMembership(t *testing.T) {
	s, _ := newTestMUR(t, "a")
	assert.True(t, s.recordUserFailure(s.originAt("a", s.networkGeneration.Load()), adapter.UserFailureDial, time.Time{}, "tcp", nil), "first call must persist")
	assert.False(t, s.recordUserFailure(s.originAt("a", s.networkGeneration.Load()), adapter.UserFailureStall, time.Time{}, "tcp", nil), "immediate burst must return false (deduped)")
	s.access.Lock()
	h, ok := s.peekHistoryLocked("a")
	s.access.Unlock()
	require.True(t, ok)
	assert.Equal(t, uint32(1), h.userFailureCount(time.Now(), s.hist.userFailureWindow),
		"successive calls within dedupe window must collapse")

	assert.False(t, s.recordUserFailure(s.originAt("nonexistent", s.networkGeneration.Load()), adapter.UserFailureDial, time.Time{}, "tcp", nil), "non-member must return false")
	s.access.Lock()
	_, exists := s.peekHistoryLocked("nonexistent")
	s.access.Unlock()
	assert.False(t, exists)
}

func TestMakeHooks_StallAppendsSingleUserFailure(t *testing.T) {
	// A stall counts as one failure — same weight as a single dial
	// error. The demote rule hits hard at three failures in window, not
	// one. (Spec change from earlier "one-shot hard demote.")
	s, _ := newTestMUR(t, "a")
	s.selections[ledger.TCP].tag.Store("a")
	s.makeHooks(s.originAt("a", s.networkGeneration.Load()), "tcp").failure(adapter.UserFailureStall, nil, time.Now())
	uf, ok := userFailures(s, "a")
	require.True(t, ok)
	require.Len(t, uf, 1,
		"a single stall must contribute exactly one user-failure timestamp")
	assert.Equal(t, adapter.UserFailureStall, uf[0].Kind,
		"the stall hook must record the failure as a stall")
}

func TestMakeHooks_PropagatesFailureKind(t *testing.T) {
	s, _ := newTestMUR(t, "a")
	s.selections[ledger.TCP].tag.Store("a")
	s.makeHooks(s.originAt("a", s.networkGeneration.Load()), "tcp").failure(adapter.UserFailureReset, nil, time.Now())
	uf, ok := userFailures(s, "a")
	require.True(t, ok)
	require.Len(t, uf, 1)
	assert.Equal(t, adapter.UserFailureReset, uf[0].Kind,
		"makeHooks must record the failure under the kind the watchdog reports")
}

func TestRecordUserFailure_AttributesDialKind(t *testing.T) {
	s, _ := newTestMUR(t, "a")
	require.True(t, s.recordUserFailure(s.originAt("a", s.networkGeneration.Load()), adapter.UserFailureDial, time.Time{}, "tcp", nil))
	uf, ok := userFailures(s, "a")
	require.True(t, ok)
	require.Len(t, uf, 1)
	assert.Equal(t, adapter.UserFailureDial, uf[0].Kind,
		"a dial-site failure must record the failure as a dial error")
}

func TestRecordUserFailure_SoftDemotedStickyStillLosesOnDelay(t *testing.T) {
	// Retention is not immunity: a soft-demoted sticky within its failure
	// budget is still judged by the ordinary switchTolerance comparison.
	s, _ := newTestMUR(t, "a", "b")
	recordSuccess(s, "a", 200)
	recordSuccess(s, "b", 100)
	s.selections[ledger.TCP].tag.Store("a")

	// addUserFailureN bypasses the dedupe window, so the soft-limit
	// failures land deterministically without depending on wall time.
	addUserFailureN(s, "a", int(s.hist.softFailLimit))

	got, _, err := s.selectOutbound("tcp", "")
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, "b", got.Tag(),
		"a soft-demoted sticky beaten by the tolerance must still hand over")
}

func TestRecordUserFailure_SoftDemotedStickyKeptOverSlowerPeer(t *testing.T) {
	// Regression guard: soft demotion must use hysteresis, not look like a
	// departed sticky just because the tag is outside the clean pool.
	s, _ := newTestMUR(t, "a", "b")
	recordSuccess(s, "a", 50)
	recordSuccess(s, "b", 100)
	s.selections[ledger.TCP].tag.Store("a")

	addUserFailureN(s, "a", int(s.hist.softFailLimit))

	got, _, err := s.selectOutbound("tcp", "")
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, "a", got.Tag(),
		"soft-demoted sticky must be kept over a strictly slower clean peer")
}

func TestRecordUserFailure_HardDemotedStickyDropsRegardlessOfDelay(t *testing.T) {
	// A hard demote is evidence the member is broken, not evidence about
	// latency, so no amount of measured speed advantage retains it.
	s, _ := newTestMUR(t, "a", "b")
	// Delays stay within switchPenaltyAltFactor of each other so the
	// hard-demote limit is not doubled; see the boost case below.
	recordSuccess(s, "a", 100)
	recordSuccess(s, "b", 200)
	s.selections[ledger.TCP].tag.Store("a")

	addUserFailureN(s, "a", int(s.hist.consecutiveFailLimit))

	got, _, err := s.selectOutbound("tcp", "")
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, "b", got.Tag(),
		"hard-demoted sticky must be dropped even for a slower clean peer")
}

func TestRecordUserFailure_RetentionBoundedBySoftLimit(t *testing.T) {
	// Speed-based soft-demote boosts must not extend sticky retention past
	// softFailLimit.
	s, _ := newTestMUR(t, "a", "b")
	recordSuccess(s, "a", 10)
	recordSuccess(s, "b", 900)
	s.selections[ledger.TCP].tag.Store("a")

	addUserFailureN(s, "a", int(s.hist.softFailLimit))
	got, _, err := s.selectOutbound("tcp", "")
	require.NoError(t, err)
	require.Equal(t, "a", got.Tag(),
		"retention must absorb the failure count that trips the soft demote")

	addUserFailureN(s, "a", 1)
	got, _, err = s.selectOutbound("tcp", "")
	require.NoError(t, err)
	assert.Equal(t, "b", got.Tag(),
		"one failure past softFailLimit must release the sticky regardless of speed")
}

func TestApplyStickiness_DepartedStickyFallsToBest(t *testing.T) {
	s, _ := newTestMUR(t, "b")
	recordSuccess(s, "b", 100)
	s.selections[ledger.TCP].tag.Store("gone")

	got, _, err := s.selectOutbound("tcp", "")
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, "b", got.Tag(),
		"a sticky that is no longer a candidate must fall through to the rank winner")
}

func TestSplitHealthyFor_PrefersCleanOverSoftOverHard(t *testing.T) {
	ob := &mockOutbound{networks: []string{"tcp", "udp"}}
	mk := func(tag string, d demoteLevel) rankedCandidate {
		return rankedCandidate{outbound: ob, tag: tag, demote: d}
	}

	s := &MutableAutoSelect{}
	// ranked must be demote-sorted (clean < soft < hard), as rankLocked returns it.
	pool, forNetwork := s.splitHealthyForLocked([]rankedCandidate{mk("clean", demoteClean), mk("soft", demoteSoft), mk("hard", demoteHard)}, "tcp")
	require.Len(t, pool, 1)
	assert.Equal(t, "clean", pool[0].tag)
	assert.Len(t, forNetwork, 3, "forNetwork keeps every tier so applyStickiness can find a demoted sticky")

	pool, _ = s.splitHealthyForLocked([]rankedCandidate{mk("soft", demoteSoft), mk("hard", demoteHard)}, "tcp")
	require.Len(t, pool, 1)
	assert.Equal(t, "soft", pool[0].tag)

	pool, _ = s.splitHealthyForLocked([]rankedCandidate{mk("hard", demoteHard)}, "tcp")
	assert.Len(t, pool, 1)
}

func TestSplitHealthyFor_KeepsSoftWhenCleanIsOtherNetwork(t *testing.T) {
	tcpOnly := &mockOutbound{tag: "tcp-only", networks: []string{"tcp"}}
	bothSoft := &mockOutbound{tag: "both-soft", networks: []string{"tcp", "udp"}}
	ranked := []rankedCandidate{
		{outbound: tcpOnly, tag: "tcp-only", demote: demoteClean, delayMs: 10},
		{outbound: bothSoft, tag: "both-soft", demote: demoteSoft, delayMs: 50},
	}
	s := &MutableAutoSelect{}
	tcpPool, _ := s.splitHealthyForLocked(ranked, "tcp")
	require.Len(t, tcpPool, 1, "tcp pool should be clean-only")
	assert.Equal(t, "tcp-only", tcpPool[0].tag)

	udpPool, _ := s.splitHealthyForLocked(ranked, "udp")
	require.Len(t, udpPool, 1, "udp pool should fall through to soft when no clean udp candidate exists")
	assert.Equal(t, "both-soft", udpPool[0].tag)
}

func TestSelectOutbound_PerNetworkPool(t *testing.T) {
	s, _ := newTestMUR(t, "tcp-only", "both-soft")
	tcpOnly := &mockOutbound{tag: "tcp-only", networks: []string{"tcp"}}
	bothSoft := &mockOutbound{tag: "both-soft", networks: []string{"tcp", "udp"}}
	s.members.Store("tcp-only", sbAdapter.Outbound(tcpOnly))
	s.members.Store("both-soft", sbAdapter.Outbound(bothSoft))
	recordSuccess(s, "tcp-only", 10)
	recordSuccess(s, "both-soft", 50)
	addUserFailureN(s, "both-soft", int(s.hist.softFailLimit))

	tcp, _, err := s.selectOutbound("tcp", "")
	require.NoError(t, err)
	require.NotNil(t, tcp)
	assert.Equal(t, "tcp-only", tcp.Tag())

	udp, _, err := s.selectOutbound("udp", "")
	require.NoError(t, err)
	require.NotNil(t, udp)
	assert.Equal(t, "both-soft", udp.Tag())
}

func TestSelectOutbound_PreservesStickyAfterUnrelatedRemove(t *testing.T) {
	s, _ := newTestMUR(t, "a", "b", "c")
	recordSuccess(s, "a", 200)
	recordSuccess(s, "b", 150)
	recordSuccess(s, "c", 50)
	s.selections[ledger.TCP].tag.Store("c")
	_, err := s.Remove("b")
	require.NoError(t, err)

	got, _, err := s.selectOutbound("tcp", "")
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, "c", got.Tag())
}

func TestSelectOutbound_RepicksWhenStickyGone(t *testing.T) {
	s, _ := newTestMUR(t, "a", "b", "c")
	recordSuccess(s, "a", 100)
	recordSuccess(s, "b", 50)
	recordSuccess(s, "c", 200)
	s.selections[ledger.TCP].tag.Store("b")
	_, err := s.Remove("b")
	require.NoError(t, err)

	got, _, err := s.selectOutbound("tcp", "")
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Contains(t, []string{"a", "c"}, got.Tag())
	assert.NotEqual(t, "b", loadString(&s.selections[ledger.TCP].tag))
}

func TestSelectOutbound_PrefersLowestSeededDelay(t *testing.T) {
	seed := func(delay uint32) *adapter.TagHistory {
		return &adapter.TagHistory{
			LastSuccessDelayMs: delay,
			LastOutcomeAt:      time.Now(),
			UpdatedAt:          time.Now(),
		}
	}
	s, obs := newTestMUR(t, "a", "b", "c")
	s.history.Store("a", seed(500))
	s.history.Store("b", seed(300))
	s.history.Store("c", seed(100))
	s.access.Lock()
	for _, tag := range s.tags {
		s.hydrateHistoryLocked(tag)
	}
	s.access.Unlock()

	got, _, err := s.selectOutbound("tcp", "")
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, "c", got.Tag())
	assert.Same(t, sbAdapter.Outbound(obs["c"]), got)
}

func TestSelectOutbound_FallsBackToTagOrderWithoutSeed(t *testing.T) {
	s, _ := newTestMUR(t, "a", "b", "c")
	got, _, err := s.selectOutbound("tcp", "")
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, "a", got.Tag())
}

func TestHydrate_DropsStaleSnapshot(t *testing.T) {
	s, _ := newTestMUR(t, "a")
	stale := &adapter.TagHistory{
		LastSuccessDelayMs: 100,
		UpdatedAt:          time.Now().Add(-2 * defaultMaxPersistedAge),
	}
	s.history.Store("a", stale)
	s.access.Lock()
	delete(s.histories, "a")
	s.hydrateHistoryLocked("a")
	_, ok := s.histories["a"]
	s.access.Unlock()
	assert.False(t, ok, "stale snapshot must not hydrate")
	assert.Nil(t, s.history.Load("a"), "stale snapshot must be deleted on hydrate too")
}

// failingConn returns firstN bytes on the first Read, then returns err.
// If failWrite is set, Write returns err instead of succeeding.
type failingConn struct {
	net.Conn
	err       error
	firstN    int
	failWrite bool
	firstDone atomic.Bool
}

func (c *failingConn) Read(p []byte) (int, error) {
	if c.firstN > 0 && c.firstDone.CompareAndSwap(false, true) {
		n := min(c.firstN, len(p))
		return n, nil
	}
	return 0, c.err
}
func (c *failingConn) Write(p []byte) (int, error) {
	if c.failWrite {
		return 0, c.err
	}
	return len(p), nil
}
func (c *failingConn) Close() error { return nil }

// failingPacketConn is the PacketConn equivalent of failingConn.
type failingPacketConn struct {
	net.PacketConn
	err error
}

func (c *failingPacketConn) ReadFrom(p []byte) (int, net.Addr, error)  { return 0, nil, c.err }
func (c *failingPacketConn) WriteTo(p []byte, _ net.Addr) (int, error) { return len(p), nil }
func (c *failingPacketConn) Close() error                              { return nil }

// addressedPacketConn stands in for a per-packet-addressed outbound conn: it
// records each WritePacket destination and, like shadowsocks, needs headroom
// around the payload.
type addressedPacketConn struct {
	net.PacketConn
	writeErr error
	written  []metadata.Socksaddr
}

const addressedFrontHeadroom, addressedRearHeadroom = 32, 16

func (c *addressedPacketConn) WritePacket(buffer *buf.Buffer, destination metadata.Socksaddr) error {
	defer buffer.Release()
	if buffer.Start() < addressedFrontHeadroom || buffer.FreeLen() < addressedRearHeadroom {
		return errors.New("insufficient headroom")
	}
	c.written = append(c.written, destination)
	return c.writeErr
}

func (c *addressedPacketConn) WriteTo(p []byte, addr net.Addr) (int, error) {
	c.written = append(c.written, metadata.SocksaddrFromNet(addr))
	return len(p), c.writeErr
}

func (c *addressedPacketConn) ReadPacket(*buf.Buffer) (metadata.Socksaddr, error) {
	return metadata.Socksaddr{}, io.EOF
}
func (c *addressedPacketConn) FrontHeadroom() int { return addressedFrontHeadroom }
func (c *addressedPacketConn) RearHeadroom() int  { return addressedRearHeadroom }
func (c *addressedPacketConn) Close() error       { return nil }

func newPayload(t *testing.T) *buf.Buffer {
	t.Helper()
	b := buf.New()
	_, err := b.WriteString("ntp")
	require.NoError(t, err)
	return b
}

func TestListenPacket_WritePacketKeepsDomainDestination(t *testing.T) {
	// A domain destination must reach the member outbound intact through the
	// group's wrappers; sing's net.PacketConn adapter would strip it to an
	// IP-only address, which per-packet-addressed outbounds reject.
	s, obs := newTestMUR(t, "a")
	recordSuccess(s, "a", 10)
	inner := &addressedPacketConn{}
	obs["a"].On("ListenPacket").Return(inner, nil)

	conn, err := s.ListenPacket(context.Background(), metadata.Socksaddr{})
	require.NoError(t, err)
	defer conn.Close()

	dst := metadata.ParseSocksaddr("time.android.com:123")
	require.NoError(t, bufio.NewPacketConn(conn).WritePacket(newPayload(t), dst),
		"the write should reach the member with the headroom it needs")
	require.Equal(t, []metadata.Socksaddr{dst}, inner.written,
		"the member must receive the domain destination")
}

func TestDataPlanePacket_WritePacketReset_AttributesFailure(t *testing.T) {
	// WritePacket shares noteIO with WriteTo, so a reset on it is charged.
	var calls atomic.Uint32
	inner := &addressedPacketConn{writeErr: connResetErr()}
	d := newDataPlanePacket(inner, time.Hour, 4, dataPlaneHooks{onFailure: func(adapter.UserFailureKind, error) { calls.Add(1) }})
	defer d.Close()

	b := buf.NewSize(128)
	b.Resize(addressedFrontHeadroom, 0)
	_, err := b.WriteString("ntp")
	require.NoError(t, err)
	require.Error(t, d.WritePacket(b, metadata.ParseSocksaddr("time.android.com:123")),
		"WritePacket should have returned the reset error")

	require.Eventually(t, func() bool { return calls.Load() == 1 },
		time.Second, 5*time.Millisecond, "a reset on WritePacket must attribute a failure")
}

func connResetErr() error {
	return &net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET}
}

// timeoutErr is a net.Error reporting a timeout.
type timeoutErr struct{}

func (timeoutErr) Error() string   { return "i/o timeout" }
func (timeoutErr) Timeout() bool   { return true }
func (timeoutErr) Temporary() bool { return false }

// fireResetFailure dispatches onFailure on its own goroutine, so failure assertions
// poll and non-failure assertions let that goroutine settle before checking.
const attributeSettle = 50 * time.Millisecond

func TestDataPlaneStream_MidStreamReset_ConnReset_AttributesFailure(t *testing.T) {
	// A conn reset mid-stream before it delivered enough to be proven must
	// still attribute a failure — the reset-on-first-data DPI case that the
	// proven-gated stall path cannot catch.
	var calls atomic.Uint32
	const provedReadBytes = 1 << 20 // never reached by the 16-byte read below
	c := &failingConn{err: connResetErr(), firstN: 16}
	d := newDataPlaneStream(c, time.Hour, provedReadBytes, dataPlaneHooks{onFailure: func(adapter.UserFailureKind, error) { calls.Add(1) }})
	defer d.Close()

	buf := make([]byte, 32)
	n, err := d.Read(buf)
	require.NoError(t, err, "first Read should succeed")
	require.Equal(t, 16, n, "first Read should return the firstN bytes")

	require.False(t, d.proven.Load(), "conn must be unproven for this case")

	_, err = d.Read(buf)
	require.Error(t, err, "second Read should have returned the reset error")

	require.Eventually(t, func() bool { return calls.Load() == 1 },
		time.Second, 5*time.Millisecond,
		"mid-stream reset on an unproven conn must attribute exactly one failure")
}

// onReset runs before the reset's error reaches the reader, unlike
// onFailure, which runs on its own goroutine.
func TestDataPlaneStream_ResetNotedSynchronously(t *testing.T) {
	var noted atomic.Bool
	c := &failingConn{err: connResetErr(), firstN: 16}
	d := newDataPlaneStream(c, time.Hour, 1<<20, dataPlaneHooks{onReset: func() { noted.Store(true) }})
	defer d.Close()
	buf := make([]byte, 32)
	_, err := d.Read(buf)
	require.NoError(t, err)
	_, err = d.Read(buf)
	require.Error(t, err)
	require.True(t, noted.Load(), "the reset is noted by the time Read returns it")
}

func TestDataPlaneStream_MidStreamReset_AttributesResetKind(t *testing.T) {
	// fireResetFailure must report the failure as a reset, not a stall, so the two
	// mid-stream failure modes stay separable downstream.
	var got atomic.Value // adapter.UserFailureKind
	c := &failingConn{err: connResetErr(), firstN: 16}
	d := newDataPlaneStream(c, time.Hour, 1<<20, dataPlaneHooks{onFailure: func(kind adapter.UserFailureKind, _ error) { got.Store(kind) }})
	defer d.Close()

	buf := make([]byte, 32)
	_, err := d.Read(buf)
	require.NoError(t, err)
	_, err = d.Read(buf)
	require.Error(t, err)

	require.Eventually(t, func() bool { return got.Load() != nil },
		time.Second, 5*time.Millisecond, "a mid-stream reset must attribute a failure")
	assert.Equal(t, adapter.UserFailureReset, got.Load().(adapter.UserFailureKind),
		"a mid-stream reset must be recorded as a reset")
}

func TestDataPlaneStream_Stall_AttributesStallKind(t *testing.T) {
	// The idle-timeout path must report a stall, complementing the reset path.
	synctest.Test(t, func(t *testing.T) {
		const idle = time.Second
		var got atomic.Value // adapter.UserFailureKind
		d := newDataPlaneStream(stallConn{}, idle, 0, dataPlaneHooks{onFailure: func(kind adapter.UserFailureKind, _ error) { got.Store(kind) }})
		defer d.Close()
		d.proven.Store(true)
		d.noteIO(dataPlaneStallMinUnanswered, nil, false)
		time.Sleep(2 * idle)
		synctest.Wait()

		require.NotNil(t, got.Load(), "a stall must attribute a failure")
		assert.Equal(t, adapter.UserFailureStall, got.Load().(adapter.UserFailureKind),
			"an idle stall must be recorded as a stall")
	})
}

func TestDataPlaneStream_MidStreamReset_ErrClosed_AttributesFailure(t *testing.T) {
	// net.ErrClosed reaching noteIO without a prior local Close means the
	// inner outbound tore its own fd down — a broken tunnel, so demote.
	var calls atomic.Uint32
	c := &failingConn{err: net.ErrClosed, firstN: 8}
	d := newDataPlaneStream(c, time.Hour, 4, dataPlaneHooks{onFailure: func(adapter.UserFailureKind, error) { calls.Add(1) }})
	defer d.Close()

	buf := make([]byte, 32)
	_, err := d.Read(buf)
	require.NoError(t, err, "first Read should succeed")

	_, err = d.Read(buf)
	require.Error(t, err, "second Read should have returned net.ErrClosed")

	require.Eventually(t, func() bool { return calls.Load() == 1 },
		time.Second, 5*time.Millisecond, "inner-conn net.ErrClosed must attribute a failure")
}

func TestDataPlaneStream_MidStreamReset_WritePath_AttributesFailure(t *testing.T) {
	// The failure path must fire on a reset Write too, not just Read.
	var calls atomic.Uint32
	c := &failingConn{err: connResetErr(), failWrite: true}
	d := newDataPlaneStream(c, time.Hour, 4, dataPlaneHooks{onFailure: func(adapter.UserFailureKind, error) { calls.Add(1) }})
	defer d.Close()

	_, err := d.Write([]byte("req"))
	require.Error(t, err, "Write should have returned the reset error")

	require.Eventually(t, func() bool { return calls.Load() == 1 },
		time.Second, 5*time.Millisecond, "mid-stream reset on Write must attribute a failure")
}

func TestDataPlanePacket_MidStreamReset_AttributesFailure(t *testing.T) {
	// dataPlanePacket shares noteIO, so a reset on the UDP read path attributes
	// the same way as the stream path.
	var calls atomic.Uint32
	c := &failingPacketConn{err: connResetErr()}
	d := newDataPlanePacket(c, time.Hour, 4, dataPlaneHooks{onFailure: func(adapter.UserFailureKind, error) { calls.Add(1) }})
	defer d.Close()

	_, _, err := d.ReadFrom(make([]byte, 32))
	require.Error(t, err, "ReadFrom should have returned the reset error")

	require.Eventually(t, func() bool { return calls.Load() == 1 },
		time.Second, 5*time.Millisecond, "mid-stream reset on the packet path must attribute a failure")
}

func TestDataPlaneStream_EOFDoesNotAttribute(t *testing.T) {
	// io.EOF is an ordinary stream end, not a tunnel failure.
	var calls atomic.Uint32
	c := &failingConn{err: io.EOF, firstN: 8}
	d := newDataPlaneStream(c, time.Hour, 4, dataPlaneHooks{onFailure: func(adapter.UserFailureKind, error) { calls.Add(1) }})
	defer d.Close()

	buf := make([]byte, 32)
	_, err := d.Read(buf)
	require.NoError(t, err, "first Read should succeed")

	_, err = d.Read(buf)
	require.Error(t, err, "second Read should have returned io.EOF")

	require.Never(t, func() bool { return calls.Load() != 0 }, 200*time.Millisecond, 5*time.Millisecond,
		"io.EOF must not attribute a failure")
}

func TestDataPlaneStream_TimeoutDoesNotAttribute(t *testing.T) {
	// A deadline is the idle stall timer's job; attributing here would
	// double-count and usurp that role.
	var calls atomic.Uint32
	c := &failingConn{err: timeoutErr{}, firstN: 8}
	d := newDataPlaneStream(c, time.Hour, 4, dataPlaneHooks{onFailure: func(adapter.UserFailureKind, error) { calls.Add(1) }})
	defer d.Close()

	buf := make([]byte, 32)
	_, err := d.Read(buf)
	require.NoError(t, err, "first Read should succeed")

	_, err = d.Read(buf)
	require.Error(t, err, "second Read should have returned a timeout error")

	require.Never(t, func() bool { return calls.Load() != 0 }, 200*time.Millisecond, 5*time.Millisecond,
		"a timeout must not attribute a failure")
}

func TestDataPlaneStream_NoAttributeAfterClose(t *testing.T) {
	// After our own Close, closeWatchdog has set stalled; a racing read that
	// surfaces net.ErrClosed must short-circuit, not attribute a phantom
	// failure.
	var calls atomic.Uint32
	c := &failingConn{err: net.ErrClosed}
	d := newDataPlaneStream(c, time.Hour, 1, dataPlaneHooks{onFailure: func(adapter.UserFailureKind, error) { calls.Add(1) }})
	require.True(t, d.closeWatchdog(), "first close")

	_, err := d.Read(make([]byte, 8))
	require.Error(t, err, "Read after Close should return an error")

	require.Never(t, func() bool { return calls.Load() != 0 }, 200*time.Millisecond, 5*time.Millisecond,
		"post-Close error must not attribute a failure")
}

func TestDataPlaneStream_FailureFiresOnce(t *testing.T) {
	// Repeated errored reads attribute at most once per conn (the fired CAS).
	var calls atomic.Uint32
	c := &failingConn{err: connResetErr()}
	d := newDataPlaneStream(c, time.Hour, 1, dataPlaneHooks{onFailure: func(adapter.UserFailureKind, error) { calls.Add(1) }})
	defer d.Close()

	for i := range 3 {
		_, err := d.Read(make([]byte, 8))
		require.Errorf(t, err, "Read %d should have returned an error", i)
	}
	require.Eventually(t, func() bool { return calls.Load() == 1 },
		time.Second, 5*time.Millisecond, "first errored read must attribute")
	time.Sleep(attributeSettle)
	assert.Equal(t, uint32(1), calls.Load(), "multiple errored reads must attribute at most once")
}

type echoConn struct{ net.Conn }

func (echoConn) Read(p []byte) (int, error)       { return len(p), nil }
func (echoConn) Write(p []byte) (int, error)      { return len(p), nil }
func (echoConn) Close() error                     { return nil }
func (echoConn) LocalAddr() net.Addr              { return nil }
func (echoConn) RemoteAddr() net.Addr             { return nil }
func (echoConn) SetDeadline(time.Time) error      { return nil }
func (echoConn) SetReadDeadline(time.Time) error  { return nil }
func (echoConn) SetWriteDeadline(time.Time) error { return nil }

func TestFullProbe_ExhaustionSignalWhenAllFail(t *testing.T) {
	runs := []struct {
		name string
		run  func(*MutableAutoSelect)
		want bool
	}{
		{"ladder signals", func(s *MutableAutoSelect) { s.runLadder("a", s.networkGeneration.Load()) }, true},
		{"background cycle signals", (*MutableAutoSelect).runProbeCycle, true},
	}
	// Prior success must not suppress exhaustion when every current probe fails.
	for _, seedPriorSuccess := range []bool{false, true} {
		for _, tt := range runs {
			t.Run(fmt.Sprintf("%s/prior success %v", tt.name, seedPriorSuccess), func(t *testing.T) {
				s, obs := newTestMUR(t, "a", "b")
				s.defaultURL = "http://probe.test/"
				if seedPriorSuccess {
					recordSuccess(s, "a", 100)
					recordSuccess(s, "b", 200)
				}
				obs["a"].On("DialContext").Return(nil, errors.New("dial denied"))
				obs["b"].On("DialContext").Return(nil, errors.New("dial denied"))

				tt.run(s)

				obs["a"].AssertNumberOfCalls(t, "DialContext", 1)
				assert.Equal(t, tt.want, exhausted(s))
			})
		}
	}
}

func TestFullProbe_StaysSilentWhenAMemberSucceeds(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(srv.Close)

	for name, run := range map[string]func(*MutableAutoSelect){
		"ladder":           func(s *MutableAutoSelect) { s.runLadder("dead", s.networkGeneration.Load()) },
		"background cycle": (*MutableAutoSelect).runProbeCycle,
	} {
		t.Run(name, func(t *testing.T) {
			s, obs := newTestMUR(t, "dead", "live")
			s.defaultURL = "http://probe.test/"
			s.cfg.ladderTotalBudget = 10 * time.Second
			recordSuccess(s, "dead", 100)
			recordSuccess(s, "live", 200)

			obs["dead"].dial = denyDial
			obs["live"].dial = func(ctx context.Context) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "tcp", srv.Listener.Addr().String())
			}

			run(s)
			assert.False(t, exhausted(s), "a probe with a live member must not signal exhaustion")
		})
	}
}

func TestExhaustionSignal_CoalescesPendingSignal(t *testing.T) {
	s, obs := newTestMUR(t, "a")
	s.defaultURL = "http://probe.test/"
	obs["a"].On("DialContext").Return(nil, errors.New("dial denied"))

	s.exhaustionCh <- struct{}{}
	require.Equal(t, 1, len(s.exhaustionCh))

	s.runLadder("a", s.networkGeneration.Load())

	select {
	case <-s.ExhaustionSignal():
	case <-time.After(2 * time.Second):
		require.FailNow(t, "coalesced exhaustion signal not delivered within timeout")
	}
	select {
	case <-s.ExhaustionSignal():
		require.FailNow(t, "exhaustion signal should not deliver a second value")
	default:
	}
}

func TestExhaustionSignal_CloseClosesChannelForRangeLoop(t *testing.T) {
	s, _ := newTestMUR(t, "a")
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range s.ExhaustionSignal() {
		}
	}()
	require.NoError(t, s.Close())
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		require.FailNow(t, "exhaustion signal range loop did not exit after Close")
	}
}

func TestRunLadder_NoStep1Retry(t *testing.T) {
	// The ladder is just a full re-probe — there is no "fast retry of
	// the failing member" anymore. After one ladder run, the failing
	// member is dialed exactly once (the probe cycle's single dial),
	// not twice.
	s, obs := newTestMUR(t, "a")
	s.defaultURL = "http://probe.test/"
	obs["a"].On("DialContext").Return(nil, errors.New("dial denied"))

	s.runLadder("a", s.networkGeneration.Load())
	obs["a"].AssertNumberOfCalls(t, "DialContext", 1)
}

// stuckDial returns a dial that ignores its ctx and blocks until the returned
// release func is called.
func stuckDial(t *testing.T) (func(context.Context) (net.Conn, error), func()) {
	stuck := make(chan struct{})
	release := sync.OnceFunc(func() { close(stuck) })
	t.Cleanup(release)
	return func(context.Context) (net.Conn, error) {
		<-stuck
		return nil, errors.New("released")
	}, release
}

func requireReturnsWithin(t *testing.T, d time.Duration, fn func(), msg string) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		fn()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(d):
		t.Fatal(msg)
	}
}

// newIdleTestMUR returns a started group whose one member fails every probe
// dial, counting them.
func newIdleTestMUR(t *testing.T) (*MutableAutoSelect, *atomic.Int32) {
	t.Helper()
	s, obs := newTestMUR(t, "a")
	s.defaultURL = "http://probe.test/"
	s.cfg.activeInterval = time.Minute
	s.cfg.idleThreshold = 5 * time.Minute
	s.started = true
	var dials atomic.Int32
	obs["a"].dial = func(ctx context.Context) (net.Conn, error) {
		dials.Add(1)
		return denyDial(ctx)
	}
	return s, &dials
}

func keepAlive(s *MutableAutoSelect) {
	s.access.Lock()
	defer s.access.Unlock()
	s.keepAliveLocked()
}

func isProbing(s *MutableAutoSelect) bool {
	s.access.Lock()
	defer s.access.Unlock()
	return s.probing
}

func denyDial(context.Context) (net.Conn, error) { return nil, errors.New("dial denied") }

// exhausted reports whether an exhaustion signal is pending, consuming it.
func exhausted(s *MutableAutoSelect) bool {
	select {
	case <-s.ExhaustionSignal():
		return true
	default:
		return false
	}
}

func withPauseManager(s *MutableAutoSelect) pause.Manager {
	s.ctx = pause.WithDefaultManager(s.ctx)
	s.registerProbePauseCallback()
	return service.FromContext[pause.Manager](s.ctx)
}

func TestKeepAlive_StopsProbingAfterIdleThreshold(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, dials := newIdleTestMUR(t)

		keepAlive(s)
		synctest.Wait()
		require.True(t, isProbing(s))
		assert.EqualValues(t, 1, dials.Load(), "the first use probes")

		time.Sleep(s.cfg.idleThreshold + time.Second)
		synctest.Wait()
		assert.False(t, isProbing(s))

		n := dials.Load()
		time.Sleep(10 * s.cfg.activeInterval)
		synctest.Wait()
		assert.Equal(t, n, dials.Load(), "a stopped loop must not probe")
	})
}

func TestKeepAlive_UseKeepsProbing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, dials := newIdleTestMUR(t)

		keepAlive(s)
		for range 10 {
			time.Sleep(s.cfg.activeInterval)
			keepAlive(s)
		}
		synctest.Wait()
		assert.True(t, isProbing(s))
		assert.EqualValues(t, 11, dials.Load(), "one probe on start plus one per interval")
	})
}

func TestKeepAlive_RestartRequestsFreshEvidence(t *testing.T) {
	tests := []struct {
		name     string
		lastUsed time.Duration
		want     int32
	}{
		{"idle longer than the interval", 2 * time.Minute, 1},
		{"used within the interval", 30 * time.Second, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, dials := newIdleTestMUR(t)
				s.lastActive = time.Now().Add(-tt.lastUsed)

				keepAlive(s)
				synctest.Wait()
				assert.True(t, isProbing(s))
				assert.Equal(t, tt.want, dials.Load())
			})
		})
	}
}

func TestKeepAlive_RestartSkipsProbeWhilePaused(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, dials := newIdleTestMUR(t)
		pm := withPauseManager(s)
		pm.NetworkPause()

		keepAlive(s)
		synctest.Wait()
		assert.True(t, isProbing(s))
		assert.Zero(t, dials.Load(), "probes while offline would count against healthy members")

		pm.NetworkWake()
		synctest.Wait()
		assert.EqualValues(t, 1, dials.Load(), "wake dispatches pending work")

		s.InterfaceUpdated(context.Background())
		synctest.Wait()
		assert.EqualValues(t, 2, dials.Load(), "the network reset forces a new probe")
	})
}

func TestInterfaceUpdated_IdleDefersProbeToNextUse(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, dials := newIdleTestMUR(t)
		s.lastActive = time.Now()

		s.InterfaceUpdated(context.Background())
		synctest.Wait()
		assert.Zero(t, dials.Load(), "an idle group must not probe on a network change")

		keepAlive(s)
		synctest.Wait()
		assert.EqualValues(t, 1, dials.Load(), "the next use probes on the new network, however recent the last use")
	})
}

func TestKeepAlive_NoLoopBeforeStartOrAfterClose(t *testing.T) {
	s, _ := newTestMUR(t, "a")
	keepAlive(s)
	assert.False(t, isProbing(s), "before PostStart")

	s.started = true
	s.cancel()
	keepAlive(s)
	assert.False(t, isProbing(s), "after Close")
}

func TestDialAndListen_StartProbing(t *testing.T) {
	tests := []struct {
		name string
		use  func(*MutableAutoSelect) error
	}{
		{"dial", func(s *MutableAutoSelect) error {
			_, err := s.DialContext(context.Background(), "tcp", metadata.Socksaddr{})
			return err
		}},
		{"listen", func(s *MutableAutoSelect) error {
			_, err := s.ListenPacket(context.Background(), metadata.Socksaddr{})
			return err
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, obs := newTestMUR(t, "a")
			s.started = true
			obs["a"].dial = denyDial
			obs["a"].On("ListenPacket").Return(nil, errors.New("listen denied"))
			require.Error(t, tt.use(s))
			assert.True(t, isProbing(s))
		})
	}
}

func TestDataPlaneStream_OnActivityFiresOnNonEmptyIO(t *testing.T) {
	var activity atomic.Uint32
	d := newDataPlaneStream(echoConn{}, time.Hour, 0, dataPlaneHooks{onActivity: func(time.Time) { activity.Add(1) }})
	defer d.Close()
	_, err := d.Write([]byte("hi"))
	require.NoError(t, err, "Write should succeed on echoConn")

	buf := make([]byte, 8)
	_, err = d.Read(buf)
	require.NoError(t, err, "Read should succeed on echoConn")

	assert.Equal(t, uint32(2), activity.Load(),
		"onActivity should fire once per non-empty Read/Write")
}

func TestKeepAlive_DataActivityKeepsProbing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := newIdleTestMUR(t)
		keepAlive(s)
		for range 10 {
			time.Sleep(s.cfg.activeInterval)
			s.noteDataActivity(time.Now())
		}
		synctest.Wait()
		assert.True(t, isProbing(s), "a long transfer with no new dials keeps the group in use")

		time.Sleep(s.cfg.idleThreshold + time.Second)
		synctest.Wait()
		assert.False(t, isProbing(s), "probing stops once the traffic does")
	})
}

func TestInterfaceUpdated_SkipsWhilePaused(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, dials := newIdleTestMUR(t)
		pm := withPauseManager(s)
		keepAlive(s)
		synctest.Wait()
		require.EqualValues(t, 1, dials.Load())

		// sing-box resets the network on suspend as well as on resume.
		pm.DevicePause()
		s.InterfaceUpdated(context.Background())
		synctest.Wait()
		assert.EqualValues(t, 1, dials.Load(), "a network reset while paused must not probe")

		pm.DeviceWake()
		synctest.Wait()
		require.EqualValues(t, 2, dials.Load())
		s.InterfaceUpdated(context.Background())
		synctest.Wait()
		assert.EqualValues(t, 3, dials.Load())
	})
}

func TestDialContext_FailoverFailureRunsLadderAfterCooldown(t *testing.T) {
	tests := []struct {
		name       string
		lastLadder time.Duration
		wantRun    bool
	}{
		{"past the cooldown", 2 * time.Minute, true},
		{"within the cooldown", 30 * time.Second, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, obs := newTestMUR(t, "a", "b")
				s.cfg.ladderCooldown = time.Minute
				for _, tag := range []string{"a", "b"} {
					recordSuccess(s, tag, 10)
					obs[tag].dial = denyDial
				}
				last := time.Now().Add(-tt.lastLadder).UnixNano()
				s.lastLadderAt.Store(last)

				_, err := s.DialContext(context.Background(), "tcp", metadata.Socksaddr{})
				require.Error(t, err)
				synctest.Wait()
				assert.Equal(t, tt.wantRun, s.lastLadderAt.Load() != last)
			})
		})
	}
}

func TestRunLadder_KeepsCooldown(t *testing.T) {
	s, _ := newTestMUR(t, "a")
	s.cfg.ladderCooldown = 5 * time.Minute
	last := time.Now().Add(-2 * time.Minute).UnixNano()
	s.lastLadderAt.Store(last)
	s.runLadder("a", s.networkGeneration.Load())
	assert.Equal(t, last, s.lastLadderAt.Load())
}

func TestResolveOptions(t *testing.T) {
	pct := func(v uint32) *uint32 { return &v }
	cfg, _ := resolveMutableAutoSelectOptions(option.MutableAutoSelectOutboundOptions{})
	assert.EqualValues(t, defaultSwitchTolerancePercent, cfg.switchTolerancePercent, "nil uses the default")
	assert.Equal(t, time.Minute, cfg.ladderCooldown)
	cfg, _ = resolveMutableAutoSelectOptions(option.MutableAutoSelectOutboundOptions{SwitchTolerancePercent: pct(0)})
	assert.Zero(t, cfg.switchTolerancePercent, "0 disables the relative check")

	_, err := NewMutableAutoSelect(context.Background(), nil, log.NewNOPFactory().Logger(), "g",
		option.MutableAutoSelectOutboundOptions{SwitchTolerancePercent: pct(101)})
	assert.Error(t, err)
	_, err = NewMutableAutoSelect(context.Background(), nil, log.NewNOPFactory().Logger(), "g",
		option.MutableAutoSelectOutboundOptions{SwitchTolerancePercent: pct(100)})
	assert.NoError(t, err)
}

func TestDataPlaneWatchdog_ActivityCountsAfterStall(t *testing.T) {
	var activity int
	var w dataPlaneWatchdog
	w.init(time.Hour, 0, dataPlaneHooks{onActivity: func(time.Time) { activity++ }})
	defer w.closeWatchdog()
	// A stall marks the watchdog but leaves the conn open.
	w.stalled.Store(true)

	w.noteIO(10, nil, true)
	assert.Equal(t, 1, activity, "traffic that resumes after a stall is still use of the group")
}

func TestKeepAlive_NoProbeWhileNetworkStillPaused(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, dials := newIdleTestMUR(t)
		pm := withPauseManager(s)
		keepAlive(s)
		synctest.Wait()
		require.EqualValues(t, 1, dials.Load())

		pm.NetworkPause()
		pm.DevicePause()
		pm.DeviceWake()
		time.Sleep(2 * s.cfg.activeInterval)
		synctest.Wait()
		assert.EqualValues(t, 1, dials.Load(), "a device wake while offline must not probe on tick")
	})
}

func TestNetworkChangeMidProbe_DiscardsExhaustion(t *testing.T) {
	tests := []struct {
		name string
		run  func(*MutableAutoSelect)
	}{
		{"background cycle", (*MutableAutoSelect).runProbeCycle},
		// The second ladder also shows the discarded one started no cooldown.
		{"ladder", func(s *MutableAutoSelect) { s.runLadder("a", s.networkGeneration.Load()) }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, obs := newTestMUR(t, "a", "b")
				s.defaultURL = "http://probe.test/"
				s.cfg.ladderTotalBudget = 2 * time.Second
				s.cfg.ladderCooldown = time.Minute
				obs["a"].dial = func(ctx context.Context) (net.Conn, error) {
					time.Sleep(500 * time.Millisecond)
					return denyDial(ctx)
				}
				obs["b"].dial = denyDial

				go tt.run(s)
				time.Sleep(100 * time.Millisecond)
				s.InterfaceUpdated(context.Background())
				time.Sleep(time.Second)
				synctest.Wait()
				assert.False(t, exhausted(s), "a probe that measured the old network must not signal exhaustion")

				tt.run(s)
				assert.True(t, exhausted(s), "a probe entirely on the new network still signals exhaustion")
			})
		})
	}
}
func TestClose_RaceWithEmitExhaustionDoesNotPanic(t *testing.T) {
	const iterations = 200
	for i := 0; i < iterations; i++ {
		s, _ := newTestMUR(t, "a")
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			s.access.Lock()
			s.emitExhaustionLocked()
			s.access.Unlock()
		}()
		go func() {
			defer wg.Done()
			_ = s.Close()
		}()
		wg.Wait()
	}
}

func TestMakeHooks_IgnoresFailureFromUnselectedTag(t *testing.T) {
	// Stale conns from a tag that is no longer selected should not keep that
	// tag demoted after traffic has moved elsewhere.
	s, _ := newTestMUR(t, "a", "b")
	s.selections[ledger.TCP].tag.Store("b")
	s.selections[ledger.UDP].tag.Store("b")

	s.makeHooks(s.originAt("a", s.networkGeneration.Load()), "tcp").failure(adapter.UserFailureStall, nil, time.Now())

	s.access.Lock()
	_, ok := s.peekHistoryLocked("a")
	s.access.Unlock()
	assert.False(t, ok,
		"a stall on a member that is no longer selected must not be recorded")
}

func TestMakeHooks_RecordsFailureFromUDPSelectionOnly(t *testing.T) {
	// The gate spans both networks: a member carrying UDP is still
	// selected even when TCP has moved elsewhere.
	s, _ := newTestMUR(t, "a", "b")
	s.selections[ledger.TCP].tag.Store("b")
	s.selections[ledger.UDP].tag.Store("a")

	s.makeHooks(s.originAt("a", s.networkGeneration.Load()), "tcp").failure(adapter.UserFailureStall, nil, time.Now())

	uf, ok := userFailures(s, "a")
	require.True(t, ok, "the udp selection must still be chargeable")
	assert.Len(t, uf, 1)
}

func TestMakeHooks_UnselectedGateDisabledByConfig(t *testing.T) {
	s, _ := newTestMUR(t, "a", "b")
	s.cfg.demoteOnlySelected = false
	s.selections[ledger.TCP].tag.Store("b")

	s.makeHooks(s.originAt("a", s.networkGeneration.Load()), "tcp").failure(adapter.UserFailureStall, nil, time.Now())

	uf, ok := userFailures(s, "a")
	require.True(t, ok, "the gate must be defeatable for rollback")
	assert.Len(t, uf, 1)
}

func TestMakeHooks_ChargesFallbackRouteEvenWhenUnselected(t *testing.T) {
	// Fast-failover conns are fresh traffic and remain chargeable even though
	// selecting an alternate does not make it sticky.
	s, _ := newTestMUR(t, "a", "b")
	s.selections[ledger.TCP].tag.Store("a")

	s.makeHooks(s.originAt("b", s.networkGeneration.Load()).on(fallbackRoute), "tcp").failure(adapter.UserFailureReset, nil, time.Now())

	uf, ok := userFailures(s, "b")
	require.True(t, ok, "a fallback-route conn must stay chargeable")
	require.Len(t, uf, 1)
	assert.Equal(t, adapter.UserFailureReset, uf[0].Kind)
}

func TestDialContext_FastFailoverConnStaysChargeable(t *testing.T) {
	// End-to-end fallback attribution: b's reset is charged to b even though
	// a remains sticky.
	s, obs := newTestMUR(t, "a", "b")
	recordSuccess(s, "a", 10)
	recordSuccess(s, "b", 20)
	obs["a"].dial = func(context.Context) (net.Conn, error) {
		return nil, errors.New("dial refused")
	}
	obs["b"].dial = func(context.Context) (net.Conn, error) {
		return &failingConn{err: connResetErr(), failWrite: true}, nil
	}

	conn, err := s.DialContext(context.Background(), "tcp", metadata.Socksaddr{})
	require.NoError(t, err, "fast failover should have produced b's conn")
	require.Equal(t, "a", loadString(&s.selections[ledger.TCP].tag),
		"fast failover must not move the sticky tag")

	_, err = conn.Write([]byte("x"))
	require.Error(t, err, "the fallback conn should fail the write")

	require.Eventually(t, func() bool {
		uf, _ := userFailures(s, "b")
		return len(uf) == 1
	}, time.Second, 5*time.Millisecond,
		"a reset on the fallback conn must be charged to b")
}

func TestApplyStickiness_UnmeasuredStickyLosesToMeasuredPeer(t *testing.T) {
	// Unknown delay is a sentinel, not a 0ms measurement; a measured clean
	// peer should outrank an unmeasured soft-demoted sticky.
	s, _ := newTestMUR(t, "a", "b")
	recordSuccess(s, "b", 300)
	s.selections[ledger.TCP].tag.Store("a")
	addUserFailureN(s, "a", int(s.hist.softFailLimit))

	got, _, err := s.selectOutbound("tcp", "")
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, "b", got.Tag(),
		"an unmeasured, soft-demoted sticky must lose to a measured clean peer")
}

func TestChargeable_Policy(t *testing.T) {
	s, _ := newTestMUR(t, "a", "b")
	s.selections[ledger.TCP].tag.Store("a")

	assert.True(t, s.chargeable("a", primaryRoute), "the selection is chargeable")
	assert.False(t, s.chargeable("b", primaryRoute), "an unselected primary conn is not")
	assert.True(t, s.chargeable("b", fallbackRoute), "a fallback route is exempt from the gate")

	s.cfg.demoteOnlySelected = false
	assert.True(t, s.chargeable("b", primaryRoute), "the gate off makes everything chargeable")
}

func TestFailoverSuccess_DoesNotRunLadder(t *testing.T) {
	tests := []struct {
		name string
		use  func(*MutableAutoSelect) (io.Closer, error)
	}{
		{"dial", func(s *MutableAutoSelect) (io.Closer, error) {
			return s.DialContext(context.Background(), "tcp", metadata.Socksaddr{})
		}},
		{"listen", func(s *MutableAutoSelect) (io.Closer, error) {
			return s.ListenPacket(context.Background(), metadata.Socksaddr{})
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, obs := newTestMUR(t, "a", "b")
				s.defaultURL = "http://probe.test/"
				recordSuccess(s, "a", 10)
				recordSuccess(s, "b", 20)
				obs["a"].dial = denyDial
				obs["a"].On("ListenPacket").Return(nil, errors.New("listen denied"))
				obs["b"].dial = func(context.Context) (net.Conn, error) { return echoConn{}, nil }
				obs["b"].On("ListenPacket").Return(&addressedPacketConn{}, nil)

				conn, err := tt.use(s)
				require.NoError(t, err)
				defer conn.Close()
				synctest.Wait()
				assert.Zero(t, s.lastLadderAt.Load(), "a failover that succeeded must not re-probe every member")
			})
		})
	}
}

func TestMakeHooks_FailureDoesNotRunLadder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, obs := newTestMUR(t, "a", "b")
		s.defaultURL = "http://probe.test/"
		obs["a"].dial = denyDial
		obs["b"].dial = denyDial
		s.selections[ledger.TCP].tag.Store("a")
		s.makeHooks(s.originAt("a", s.networkGeneration.Load()), "tcp").failure(adapter.UserFailureReset, nil, time.Now())
		synctest.Wait()
		assert.Zero(t, s.lastLadderAt.Load(), "a data-plane failure must not re-probe every member")
	})
}

// seedProbe records an outcome for tag as a probe of its current URL on the
// current network would.
func seedProbe(s *MutableAutoSelect, tag string, success bool, delayMs uint32) {
	s.access.Lock()
	defer s.access.Unlock()
	out, ok := s.members.Load(tag)
	if !ok {
		return
	}
	s.recordProbeOutcomeLocked(tag, &probeOutcome{
		success:    success,
		delayMs:    delayMs,
		started:    time.Now(),
		generation: s.networkGeneration.Load(),
		url:        s.probeURLForLocked(tag),
		lastResort: behaviorFor(out.Type()).lastResort,
	})
}

func switchAfterConfirmedFailure(s *MutableAutoSelect, failedTag, replacementTag string) {
	s.access.Lock()
	defer s.access.Unlock()
	s.trySwitchAfterConfirmedFailureLocked(failedTag, replacementTag, time.Time{})
}

func TestSetURLOverrides_MarksChangedMembersStale(t *testing.T) {
	tests := []struct {
		name      string
		overrides map[string]string
	}{
		{"changed", map[string]string{"a": "https://override.example/a?token=2", "b": "https://override.example/b"}},
		{"partial", map[string]string{"a": "https://override.example/a?token=2"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, _ := newTestMUR(t, "a", "b")
			pm := withPauseManager(s)
			s.urlOverrides = map[string]string{"a": "https://override.example/a?token=1", "b": "https://override.example/b"}
			recordSuccess(s, "a", 100)
			recordSuccess(s, "b", 200)
			s.hist.userFailureDedupeWindow = 0
			for range s.hist.consecutiveFailLimit {
				s.recordUserFailure(s.originAt("a", s.networkGeneration.Load()), adapter.UserFailureNoResponse, time.Time{}, "tcp", nil)
			}
			// Paused after the failures, which a paused network doesn't charge.
			pm.NetworkPause()
			s.access.Lock()
			s.historyForLocked("a").startRecoveryGate(time.Now())
			s.access.Unlock()

			seedProbe(s, "a", true, 100)
			seedProbe(s, "b", true, 200)
			s.SetURLOverrides(tt.overrides)
			assert.Equal(t, "https://override.example/b", s.probeURLForLocked("b"), "an omitted or unchanged override is kept")

			h, ok := s.peekHistoryLocked("a")
			require.True(t, ok, "a changed override keeps the member's history")
			delay, _, uf, gated := h.snapshot(time.Now(), s.hist.userFailureWindow)
			assert.Equal(t, uint32(100), delay)
			assert.Equal(t, int(s.hist.consecutiveFailLimit), uf)
			assert.True(t, gated)
			persisted := s.history.Load("a")
			require.NotNil(t, persisted)
			assert.True(t, persisted.HardDemoted)
			assert.False(t, s.hasFreshProbeOutcomeLocked("a", time.Now()), "the probe outcome is stale")
			assert.True(t, s.hasFreshProbeOutcomeLocked("b", time.Now()), "an unchanged URL keeps its outcome")

			require.Equal(t, probeForced, s.probeMembers["a"].need)

		})
	}
}

func TestSetURLOverrides_KeepsPersistedOnlyEntry(t *testing.T) {
	s, _ := newTestMUR(t, "a")
	withPauseManager(s).NetworkPause()
	now := time.Now()
	s.history.Store("a", &adapter.TagHistory{LastSuccessDelayMs: 100, LastOutcomeAt: now, UpdatedAt: now})

	s.SetURLOverrides(map[string]string{"a": "https://override.example/a?token=2"})

	persisted := s.history.Load("a")
	require.NotNil(t, persisted)
	assert.Equal(t, uint32(100), persisted.LastSuccessDelayMs)
	assert.Equal(t, now, persisted.UpdatedAt, "the entry keeps its original age")

	require.Equal(t, probeForced, s.probeMembers["a"].need)
}

func TestStartFailureUnregistersPauseCallback(t *testing.T) {
	ctx := pause.WithDefaultManager(t.Context())
	ctx = service.ContextWith[sbAdapter.OutboundManager](ctx, &mockOutboundManager{})
	out, err := NewMutableAutoSelect(ctx, nil, log.NewNOPFactory().Logger(), "auto",
		option.MutableAutoSelectOutboundOptions{Outbounds: []string{"missing"}})
	require.NoError(t, err)
	s := out.(*MutableAutoSelect)
	require.NotNil(t, s.pauseCallback)
	require.Error(t, s.Start())
	require.Nil(t, s.pauseCallback)
}

func TestBeatsOnDelay_DefaultTolerance(t *testing.T) {
	cfg, _ := resolveMutableAutoSelectOptions(option.MutableAutoSelectOutboundOptions{})
	s := &MutableAutoSelect{cfg: cfg}
	assert.True(t, s.beatsOnDelay(60, 350))
	assert.False(t, s.beatsOnDelay(50, 130), "an 80ms gain is under the absolute tolerance")
	assert.False(t, s.beatsOnDelay(300, 400), "a 25% gain is under the percentage")
}

func TestDialContext_FailoverAfterNetworkChangeUsesCurrentGeneration(t *testing.T) {
	t.Run("fallback conn failure counts", func(t *testing.T) {
		s, obs := newTestMUR(t, "a", "b")
		recordSuccess(s, "a", 10)
		recordSuccess(s, "b", 20)
		obs["a"].dial = func(context.Context) (net.Conn, error) {
			s.InterfaceUpdated(context.Background())
			return nil, errors.New("dial refused")
		}
		obs["b"].dial = func(context.Context) (net.Conn, error) {
			return &failingConn{err: connResetErr(), failWrite: true}, nil
		}

		conn, err := s.DialContext(context.Background(), "tcp", metadata.Socksaddr{})
		require.NoError(t, err)
		_, err = conn.Write([]byte("x"))
		require.Error(t, err)

		require.Eventually(t, func() bool {
			uf, _ := userFailures(s, "b")
			return len(uf) == 1
		}, time.Second, 5*time.Millisecond, "the fallback conn belongs to the network it was dialed on")
		uf, _ := userFailures(s, "a")
		assert.Empty(t, uf, "the primary's failure belongs to the previous network")
	})
	t.Run("fallback dial failure counts and runs the ladder", func(t *testing.T) {
		s, obs := newTestMUR(t, "a", "b")
		recordSuccess(s, "a", 10)
		recordSuccess(s, "b", 20)
		var changed atomic.Bool
		obs["a"].dial = func(context.Context) (net.Conn, error) {
			if !changed.Swap(true) {
				s.InterfaceUpdated(context.Background())
			}
			return nil, errors.New("dial refused")
		}
		obs["b"].dial = func(context.Context) (net.Conn, error) {
			return nil, errors.New("dial refused")
		}

		_, err := s.DialContext(context.Background(), "tcp", metadata.Socksaddr{})
		require.Error(t, err)

		uf, _ := userFailures(s, "b")
		assert.Len(t, uf, 1)
		require.Eventually(t, func() bool { return s.lastLadderAt.Load() != 0 },
			time.Second, 5*time.Millisecond, "the ladder runs on the current network")
	})
}

func TestListenPacket_FailoverAfterNetworkChangeUsesCurrentGeneration(t *testing.T) {
	s, obs := newTestMUR(t, "a", "b")
	recordSuccess(s, "a", 10)
	recordSuccess(s, "b", 20)
	obs["a"].On("ListenPacket").Run(func(mock.Arguments) {
		s.InterfaceUpdated(context.Background())
	}).Return(nil, errors.New("listen refused")).Once()
	obs["a"].On("ListenPacket").Return(nil, errors.New("listen refused"))
	obs["b"].On("ListenPacket").Return(nil, errors.New("listen refused"))

	_, err := s.ListenPacket(context.Background(), metadata.Socksaddr{})
	require.Error(t, err)

	uf, _ := userFailures(s, "b")
	assert.Len(t, uf, 1)
	require.Eventually(t, func() bool { return s.lastLadderAt.Load() != 0 },
		time.Second, 5*time.Millisecond, "the ladder runs on the current network")
}

func TestStaleFailureWithoutAlternateRunsNoLadder(t *testing.T) {
	for _, network := range []string{"tcp", "udp"} {
		t.Run(network, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, obs := newTestMUR(t, "a")
				recordSuccess(s, "a", 10)
				networkChanged := func() { s.InterfaceUpdated(context.Background()) }
				if network == "tcp" {
					obs["a"].dial = func(context.Context) (net.Conn, error) {
						networkChanged()
						return nil, errors.New("dial refused")
					}
					_, err := s.DialContext(context.Background(), "tcp", metadata.Socksaddr{})
					require.Error(t, err)
				} else {
					obs["a"].On("ListenPacket").Run(func(mock.Arguments) { networkChanged() }).
						Return(nil, errors.New("listen refused"))
					_, err := s.ListenPacket(context.Background(), metadata.Socksaddr{})
					require.Error(t, err)
				}
				synctest.Wait()
				assert.Zero(t, s.lastLadderAt.Load(), "a failure from the previous network starts no ladder")
				assert.False(t, exhausted(s))
			})
		})
	}
}

func TestCloseConcurrentWithPauseEvents(t *testing.T) {
	for range 50 {
		// Built without newTestMUR so that no cleanup Close can block behind a
		// deadlocked one and hide the failure.
		ctx := pause.WithDefaultManager(t.Context())
		pm := service.FromContext[pause.Manager](ctx)
		out, err := NewMutableAutoSelect(ctx, nil, log.NewNOPFactory().Logger(), "auto",
			option.MutableAutoSelectOutboundOptions{})
		require.NoError(t, err)
		s := out.(*MutableAutoSelect)
		var wg sync.WaitGroup
		wg.Go(func() { s.Close() })
		wg.Go(func() {
			pm.DevicePause()
			pm.NetworkPause()
			pm.DeviceWake()
			pm.NetworkWake()
		})
		done := make(chan struct{})
		go func() { wg.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("Close and pause-callback delivery deadlocked")
		}
		require.Nil(t, s.pauseCallback)
	}
}

func TestProbeTimeoutOverrides(t *testing.T) {
	out, err := NewMutableAutoSelect(context.Background(), nil, log.NewNOPFactory().Logger(), "g",
		option.MutableAutoSelectOutboundOptions{ProbeTimeoutsMs: map[string]uint32{
			lConst.TypeHysteria2X: 5000,
			C.TypeShadowsocks:     100,    // under the floor
			lConst.TypeSamizdat:   120000, // over the ceiling
		}})
	require.NoError(t, err)
	s := out.(*MutableAutoSelect)

	assert.Equal(t, 5*time.Second, s.behavior(lConst.TypeHysteria2X).probeTimeout, "the override replaces the built-in 3s")
	assert.Equal(t, behaviorFor(C.TypeShadowsocks).probeTimeout, s.behavior(C.TypeShadowsocks).probeTimeout,
		"an override below the floor is ignored")
	assert.Equal(t, behaviorFor(lConst.TypeSamizdat).probeTimeout, s.behavior(lConst.TypeSamizdat).probeTimeout,
		"an override above the ceiling is ignored")
	assert.Equal(t, behaviorFor(C.TypeVLESS).probeTimeout, s.behavior(C.TypeVLESS).probeTimeout,
		"an unlisted type keeps its built-in timeout")

	s.SetProbeTimeouts(map[string]uint32{C.TypeVLESS: 4000})
	assert.Equal(t, behaviorFor(lConst.TypeHysteria2X).probeTimeout, s.behavior(lConst.TypeHysteria2X).probeTimeout,
		"SetProbeTimeouts replaces the set, so a type it drops reverts to its default")
	assert.Equal(t, 4*time.Second, s.behavior(C.TypeVLESS).probeTimeout)

	s.SetProbeTimeouts(nil)
	assert.Equal(t, behaviorFor(C.TypeVLESS).probeTimeout, s.behavior(C.TypeVLESS).probeTimeout)

	tor := s.behavior(C.TypeTor)
	assert.True(t, tor.excludeFromPool, "an override never brings an excluded type into the pool")
}

func (s *MutableAutoSelect) selectOutbound(network, excludeTag string) (sbAdapter.Outbound, uint64, error) {
	origin, err := s.selectOrigin(network, excludeTag, primaryRoute)
	return origin.out, origin.generation, err
}

// originOf returns the origin of a conn about to be set up through o.
func (s *MutableAutoSelect) originOf(o sbAdapter.Outbound, route routeKind, generation uint64) connOrigin {
	s.access.Lock()
	defer s.access.Unlock()
	return s.originOfLocked(o, route, generation)
}

// originAt returns the origin, on network generation generation, of a conn
// set up through tag's member, or through an outbound that never was one if
// tag isn't a member.
func (s *MutableAutoSelect) originAt(tag string, generation uint64) connOrigin {
	if out, ok := s.members.Load(tag); ok {
		return s.originOf(out, primaryRoute, generation)
	}
	return connOrigin{out: &mockOutbound{tag: tag}, generation: generation}
}

// on returns o for a conn on route.
func (o connOrigin) on(route routeKind) connOrigin {
	o.route = route
	return o
}

// trialOriginAt returns the origin, on network generation generation, of a
// trial conn through tag's member made for trialFor, the selection now.
func (s *MutableAutoSelect) trialOriginAt(tag string, generation uint64, trialFor string) connOrigin {
	o := s.originAt(tag, generation).on(trialRoute)
	o.trialFor = trialFor
	s.access.Lock()
	defer s.access.Unlock()
	if state := s.probeMembers[trialFor]; state != nil {
		o.trialForMembership = state.membershipID
	}
	return o
}

// userFailureCount returns how many user-traffic failures h's window counts
// at now.
func (h *localHistory) userFailureCount(now time.Time, window time.Duration) uint32 {
	_, _, n, _ := h.snapshot(now, window)
	return uint32(n)
}

// A member charged faster than the window holds raw failures still has every
// failure dedupe keeps counted.
func TestLocalHistory_FrequentFailuresKeepCounting(t *testing.T) {
	h := newLocalHistory()
	t0 := time.Unix(1_000_000_000, 0)
	window, dedupe := defaultUserFailureWindow, defaultUserFailureDedupeWindow
	var at time.Time
	for i := range 170 * 6 {
		at = t0.Add(time.Duration(i) * time.Second / 6)
		h.addUserFailure(adapter.UserFailure{At: at, Kind: adapter.UserFailureReset}, ledger.TCP, window, dedupe)
	}
	_, _, userFails, _ := h.snapshot(at, window)
	assert.Equal(t, 4, userFails, "kept at 0s, 45s, 90s and 135s")
}

// A failure dedupe drops stays dropped once the one that kept it out leaves
// the window, live and persisted alike.
func TestLocalHistory_DedupedFailureStaysOutOnceItsKeeperAgesOut(t *testing.T) {
	h := newLocalHistory()
	t0 := time.Unix(1_000_000_000, 0)
	p := defaultHistoryParams()
	window, dedupe := p.userFailureWindow, p.userFailureDedupeWindow
	h.addUserFailure(adapter.UserFailure{At: t0, Kind: adapter.UserFailureReset}, ledger.TCP, window, dedupe)
	h.addUserFailure(adapter.UserFailure{At: t0.Add(44 * time.Second), Kind: adapter.UserFailureReset}, ledger.TCP, window, dedupe)
	_, _, userFails, _ := h.snapshot(t0.Add(time.Minute), window)
	require.Equal(t, 1, userFails)
	later := t0.Add(window + time.Second)
	_, _, userFails, _ = h.snapshot(later, window)
	assert.Zero(t, userFails)
	assert.Empty(t, h.toTagHistory(later, p).UserFailures)
}

// windowOracle is the failure window's spec, kept the plain way: every
// failure charged and not withdrawn, deduped in time order from the first,
// counted while within the window.
type windowOracle struct {
	failures       []windowFailure
	window, dedupe time.Duration
}

func (o *windowOracle) kept(now time.Time) []adapter.UserFailure {
	var kept []adapter.UserFailure
	var last time.Time
	for i, f := range o.failures {
		if i > 0 && f.At.Sub(last) < o.dedupe {
			continue
		}
		last = f.At
		if ledger.AgeWithin(now, f.At, o.window) {
			kept = append(kept, f.UserFailure)
		}
	}
	return kept
}

// The window keeps what its spec keeps after every report, for failures
// charged and answers reported up to reportLateness late, in any order.
func TestLocalHistory_WindowMatchesOracle(t *testing.T) {
	p := defaultHistoryParams()
	t0 := time.Unix(1_000_000_000, 0)
	type report struct {
		failure     *windowFailure
		at, started time.Time
		net         ledger.Net
		deliver     time.Time
	}
	r := rand.New(rand.NewPCG(4, 4))
	for range 300 {
		var reports []report
		seen := map[time.Time]bool{}
		span := 60 + r.IntN(900)
		for range 1 + r.IntN(120) {
			at := t0.Add(time.Duration(r.IntN(span*1000)) * time.Millisecond)
			if seen[at] {
				continue
			}
			seen[at] = true
			deliver := at.Add(time.Duration(r.IntN(int(reportLateness/time.Millisecond)+1)) * time.Millisecond)
			if r.IntN(4) == 0 {
				started := at.Add(-time.Duration(r.IntN(30)) * time.Second)
				reports = append(reports, report{at: at, started: started, net: ledger.Net(r.IntN(2)), deliver: deliver})
				continue
			}
			f := windowFailure{UserFailure: adapter.UserFailure{At: at, Kind: adapter.UserFailureReset}, net: int8(r.IntN(2))}
			if f.net == int8(ledger.TCP) && r.IntN(3) == 0 {
				f.silentFrom = at.Add(-time.Duration(r.IntN(20)) * time.Second)
			}
			reports = append(reports, report{failure: &f, deliver: deliver})
		}
		slices.SortStableFunc(reports, func(a, b report) int { return a.deliver.Compare(b.deliver) })
		h, o := newLocalHistory(), &windowOracle{window: p.userFailureWindow, dedupe: p.userFailureDedupeWindow}
		for i, rep := range reports {
			if f := rep.failure; f != nil {
				h.chargeUserFailure(*f, p.userFailureWindow, p.userFailureDedupeWindow)
				k, _ := slices.BinarySearchFunc(o.failures, *f, func(a, b windowFailure) int { return a.At.Compare(b.At) })
				o.failures = slices.Insert(o.failures, k, *f)
			} else {
				// Only what is already charged is withdrawn; a failure
				// charged after its answer is kept out by its charger.
				served, from := rep.started, rep.at.Add(-reportLateness)
				if rep.net == ledger.UDP {
					served = rep.at
				}
				o.failures = slices.DeleteFunc(o.failures, func(f windowFailure) bool {
					return f.net == int8(rep.net) && !f.At.Before(from) &&
						(f.At.Before(served) || !f.silentFrom.IsZero() && rep.started.After(f.silentFrom))
				})
				h.withdrawServed(rep.at, rep.started, rep.net)
			}
			persisted := h.toTagHistory(rep.deliver, p)
			require.Equal(t, o.kept(rep.deliver), persisted.UserFailures, "after %d of %d", i+1, len(reports))
			_, _, reloaded, _ := hydrateLocalHistory(persisted, rep.deliver, p.userFailureWindow).snapshot(rep.deliver, p.userFailureWindow)
			require.Equal(t, len(persisted.UserFailures), reloaded, "reloaded after %d of %d", i+1, len(reports))
		}
		if len(reports) == 0 {
			continue
		}
		end := reports[len(reports)-1].deliver
		for _, d := range []time.Duration{time.Minute, p.userFailureWindow, 2 * p.userFailureWindow} {
			_, _, userFails, _ := h.snapshot(end.Add(d), p.userFailureWindow)
			require.Equal(t, len(o.kept(end.Add(d))), userFails, "%v after the last report", d)
		}
	}
}

// Failures charged faster than maxUserFailures within windowSettle settle
// early: the pending ones stay bounded and the count holds what dedupe keeps.
func TestLocalHistory_PendingOverflowSettlesEarly(t *testing.T) {
	h := newLocalHistory()
	t0 := time.Unix(1_000_000_000, 0)
	window, dedupe := defaultUserFailureWindow, defaultUserFailureDedupeWindow
	var at time.Time
	for i := range 100 * 30 {
		at = t0.Add(time.Duration(i) * time.Second / 30)
		h.addUserFailure(adapter.UserFailure{At: at, Kind: adapter.UserFailureReset}, ledger.TCP, window, dedupe)
		require.LessOrEqual(t, len(h.pending), maxUserFailures)
	}
	_, _, userFails, _ := h.snapshot(at, window)
	assert.Equal(t, 3, userFails, "kept at 0s, 45s and 90s")

	// One charged late, before what settled early, is dropped.
	settledThrough := h.settledThrough
	late := windowFailure{UserFailure: adapter.UserFailure{At: settledThrough.Add(-time.Second), Kind: adapter.UserFailureStall}, net: int8(ledger.TCP)}
	raised, changed := h.chargeUserFailure(late, window, dedupe)
	assert.False(t, raised || changed)
	assert.Equal(t, settledThrough, h.settledThrough)
	assert.NotContains(t, h.pending, late)
}
