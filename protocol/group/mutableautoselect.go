package group

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"maps"
	"net/url"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	A "github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/adapter/outbound"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing/common"
	N "github.com/sagernet/sing/common/network"
	"github.com/sagernet/sing/common/x/list"
	"github.com/sagernet/sing/service"
	"github.com/sagernet/sing/service/pause"

	"github.com/getlantern/lantern-box/adapter"
	"github.com/getlantern/lantern-box/constant"
	lLog "github.com/getlantern/lantern-box/log"
	"github.com/getlantern/lantern-box/option"
	"github.com/getlantern/lantern-box/protocol/group/internal/ledger"
)

func RegisterMutableAutoSelect(registry *outbound.Registry) {
	outbound.Register[option.MutableAutoSelectOutboundOptions](registry, constant.TypeMutableAutoSelect, NewMutableAutoSelect)
}

var (
	_ adapter.MutableOutboundGroup = (*MutableAutoSelect)(nil)
	_ A.OutboundGroup              = (*MutableAutoSelect)(nil)
	_ A.URLTestGroup               = (*MutableAutoSelect)(nil)
	_ A.InterfaceUpdateListener    = (*MutableAutoSelect)(nil)
	_ A.ConnectionHandler          = (*MutableAutoSelect)(nil)
	_ A.PacketConnectionHandler    = (*MutableAutoSelect)(nil)
	_ adapter.URLOverrideSetter    = (*MutableAutoSelect)(nil)
	_ adapter.OutboundChecker      = (*MutableAutoSelect)(nil)
	_ adapter.ExhaustionSignaler   = (*MutableAutoSelect)(nil)
)

// MutableAutoSelect is the client-side server-selection group.
type MutableAutoSelect struct {
	outbound.Adapter
	ctx         context.Context
	cancel      context.CancelFunc
	outboundMgr A.OutboundManager
	connMgr     A.ConnectionManager
	logger      log.ContextLogger

	access       sync.Mutex
	tags         []string
	members      map[string]*memberState
	urlOverrides map[string]string
	defaultURL   string
	// probeTimeouts overrides behaviorFor's probe timeout by outbound type.
	// SetProbeTimeouts writes it without access held, so it is swapped whole.
	probeTimeouts atomic.Pointer[map[string]time.Duration]
	histories     map[string]*localHistory
	// book holds the members' user-traffic evidence; use evidenceLocked.
	// Guarded by access.
	book    *ledger.Book
	cfg     mutableAutoSelectConfig
	hist    historyParams
	history adapter.AutoSelectHistoryStorage

	// Scratch buffers reused across calls by rankLocked and splitHealthyForLocked
	// to avoid per-dial allocation; guarded by access, which their callers hold
	// while consuming the returned slice before releasing it.
	scratchRanked []rankedCandidate
	scratchSplit  []rankedCandidate
	// scratchDispatch is dispatchProbesLocked's, which never runs inside
	// itself.
	scratchDispatch []string
	// Guarded by access: forceQueue orders the forced probes
	// forceProbesLocked requested, for dispatch.
	forceQueue []string

	// selections holds each network's selection, indexed by ledger.Net.
	selections [2]networkSelection

	inFlightProbes   map[A.Outbound]*probeAttempt
	probeSlotsUsed   int
	probeSequence    uint64
	nextMembershipID uint64
	probeChanged     chan struct{}
	periodicWaiter   *probeWaiter
	urlWaiters       map[*probeWaiter]struct{}
	ladderWaiter     *probeWaiter
	periodicTimer    *time.Timer
	idleTimer        *time.Timer
	// pauseEpoch is guarded by access.
	pauseEpoch uint64
	// pausedSince is when the current pause began, zero once the wake is
	// handled. Guarded by access.
	pausedSince         time.Time
	pauseCallbackAccess sync.Mutex
	probePauseManager   pause.Manager
	pauseCallback       *list.Element[pause.Callback]
	lastLadderAt        atomic.Int64
	// lastNetworkAdvanceAt is guarded by access.
	lastNetworkAdvanceAt time.Time
	// networkChanges holds, oldest first and guarded by access, the network
	// changes within reportLateness of the latest: whatever a report may
	// still need to place its I/O before or after.
	networkChanges []networkChange
	exhaustionCh   chan struct{}
	// Guarded by access.
	lastConfirmedFailureSwitch struct {
		at          time.Time
		selectedTag string
	}
	// Guarded by access: a TCP selection whose confirmations failed twice
	// from since, waiting from at for a replacement's probe to pass.
	pendingConfirmedFailure struct {
		tag       string
		since, at time.Time
		// replacementFailed is set once a member tag could move to failed a
		// probe while the switch was pending.
		replacementFailed bool
		// awaitingProbes is set while probes that can decide the switch are
		// requested or running; they may conclude it past
		// confirmStrikeWindow.
		awaitingProbes bool
		// outagePassed, set for a switch that follows the selection's failed
		// probe after an outage, is the member whose pass ended the outage;
		// such a switch is dropped once the selection answers traffic after
		// since.
		outagePassed string
	}
	// Guarded by access: outageSince is set while an outage of the
	// device's own network is suspected, since the selection and every
	// replacement failed their probes. outageEvidence is when the failures
	// behind the latest suspicion began, and pastOutages the latest
	// maxPastOutages suspicions, each from its evidence to when an answer or
	// a passing probe cleared it.
	outageSince, outageEvidence time.Time
	pastOutages                 []timeSpan
	// Guarded by access: outageRecheck probes for the end of a suspected
	// outage; afterOutage is the TCP selection probed again once passed's
	// pass ended one. at is when that pass completed, or the wake after a
	// pause that interrupted the selection's probe. replaceAfter, set at the
	// wake after a pause that interrupted the probe or the switch that
	// followed, is when a pass the selection may move to must come after.
	outageRecheck *time.Timer
	// recheckNext is where in the replacement pool the next recheck starts,
	// so successive rechecks cover every member.
	recheckNext int
	afterOutage struct {
		tag, passed      string
		at, replaceAfter time.Time
	}
	// Guarded by access: when traffic on the current network last showed the
	// device's own network up (noteNetworkUpLocked).
	networkUpAt time.Time
	// Guarded by access: replacementWake retries releases that wait on
	// higher-ranked members' probes, at replacementWakeAt.
	replacementWake   *time.Timer
	replacementWakeAt time.Time
	// Guarded by access: releaseAnchors holds, for each release that waited
	// on higher-ranked members' probes, when an evaluation first found it a
	// member to go to, which bounds the wait however many pass after.
	releaseAnchors map[releaseKey]releaseAnchor
	// udpHandles holds each member's open UDP handles, so a member released
	// as the UDP selection for failing can have its stuck sessions closed.
	// Guarded by access.
	udpHandles map[string]map[*dataPlanePacket]struct{}
	// tcpStreams holds each member's open TCP conns, so a member released
	// as the TCP selection for failing can have those still awaiting their
	// first response closed. Guarded by access.
	tcpStreams map[string]map[*dataPlaneStream]struct{}

	// Guarded by access. probing is set while the background loop runs.
	lastActive time.Time
	probing    bool
	// Unix-nano of the most recent non-empty data-plane Read or Write.
	lastDataAt atomic.Int64
	// networkGeneration fences work across interface changes; written under access.
	networkGeneration atomic.Uint64
	// lastHandle numbers the UDP handles the group wraps.
	lastHandle atomic.Uint64

	started   bool
	closeOnce sync.Once
}

type memberState struct {
	outbound A.Outbound
	// Removing and re-adding the same outbound gives it a new membershipID.
	membershipID uint64
	// evidence is cached on first access.
	evidence *ledger.Member
	need     probeNeed
	// inForceQueue is set only while dispatchOrderLocked runs, for a tag
	// in forceQueue.
	inForceQueue bool
	// confirmationPending waits for an attempt sequenced after confirmSequence;
	// two failed ones in a row may switch TCP selection to replacement.
	confirmationPending bool
	confirmSequence     uint64
	replacement         string
	// firstConfirmFailedAt is when a confirmation first failed, awaiting the
	// next one; zero otherwise. confirmedAt is when a confirmation last
	// concluded.
	firstConfirmFailedAt time.Time
	confirmedAt          time.Time
	outcome              *probeOutcome
}

// networkSelection is one network's selected member and the state kept
// about it.
type networkSelection struct {
	// tag is the selected member's tag, "" when unset. It changes only under
	// access but is read without it, as by Now(); a stale tag is harmless:
	// the in-pool check in applyStickiness drops it.
	tag atomic.Value // string
	// Guarded by access: since is when tag became the selection, and
	// lastStreakSwitch when the selection was last released for consecutive
	// failures.
	since            time.Time
	lastStreakSwitch time.Time
	// Guarded by access: when the failing probe began that last hard-demoted
	// the selection, which was then released. A delay measured by a probe
	// started earlier says nothing of the network since.
	releasedSince time.Time
	// Guarded by access: the trials of user traffic on another member.
	trials trialState
	// Guarded by access: which holds on releasing the selection were logged,
	// read only to log each once per run it holds.
	heldLogged heldLog
}

type mutableAutoSelectConfig struct {
	switchTolerance                time.Duration
	switchTolerancePercent         uint32
	activeInterval                 time.Duration
	idleThreshold                  time.Duration
	ladderTotalBudget              time.Duration
	ladderCooldown                 time.Duration
	confirmedFailureSwitchCooldown time.Duration
	dataPlaneIdle                  time.Duration
	dataPlaneFirstResponseTimeout  time.Duration
	dataPlaneProvedRead            uint64
	demoteOnlySelected             bool
	maxPersistedAge                time.Duration
	probeConcurrency               int
}

func resolveMutableAutoSelectOptions(o option.MutableAutoSelectOutboundOptions) (mutableAutoSelectConfig, historyParams) {
	cfg := mutableAutoSelectConfig{
		switchTolerance:                cmp.Or(time.Duration(o.SwitchToleranceMs)*time.Millisecond, defaultSwitchTolerance),
		switchTolerancePercent:         defaultSwitchTolerancePercent,
		activeInterval:                 cmp.Or(time.Duration(o.BackgroundIntervalSeconds)*time.Second, defaultBackgroundInterval),
		idleThreshold:                  cmp.Or(time.Duration(o.IdleThresholdSeconds)*time.Second, defaultIdleThreshold),
		ladderTotalBudget:              cmp.Or(time.Duration(o.LadderTotalBudgetSeconds)*time.Second, defaultLadderTotalBudget),
		ladderCooldown:                 cmp.Or(time.Duration(o.LadderCooldownSeconds)*time.Second, defaultLadderCooldown),
		confirmedFailureSwitchCooldown: cmp.Or(time.Duration(o.ConfirmedFailureSwitchCooldownSeconds)*time.Second, defaultConfirmedFailureSwitchCooldown),
		dataPlaneIdle:                  cmp.Or(time.Duration(o.DataPlaneIdleSeconds)*time.Second, defaultDataPlaneIdle),
		dataPlaneFirstResponseTimeout:  defaultFirstResponseTimeout,
		dataPlaneProvedRead:            cmp.Or(uint64(o.DataPlaneProvedReadBytes), defaultDataPlaneProvedReadBytes),
		demoteOnlySelected:             o.DemoteOnlySelectedTag == nil || *o.DemoteOnlySelectedTag,
		maxPersistedAge:                cmp.Or(time.Duration(o.MaxPersistedAgeSeconds)*time.Second, defaultMaxPersistedAge),
		probeConcurrency:               cmp.Or(int(o.ProbeConcurrency), defaultProbeConcurrency),
	}
	if o.SwitchTolerancePercent != nil {
		cfg.switchTolerancePercent = *o.SwitchTolerancePercent
	}
	hp := defaultHistoryParams()
	hp.consecutiveFailLimit = cmp.Or(o.ConsecutiveFailureLimit, hp.consecutiveFailLimit)
	hp.softFailLimit = cmp.Or(o.SoftDemoteLimit, hp.softFailLimit)
	hp.userFailureWindow = cmp.Or(time.Duration(o.UserFailureWindowSeconds)*time.Second, hp.userFailureWindow)
	hp.userFailureDedupeWindow = cmp.Or(time.Duration(o.UserFailureDedupeWindowSeconds)*time.Second, hp.userFailureDedupeWindow)
	return cfg, hp
}

func NewMutableAutoSelect(ctx context.Context, _ A.Router, logger log.ContextLogger, tag string, options option.MutableAutoSelectOutboundOptions) (A.Outbound, error) {
	if p := options.SwitchTolerancePercent; p != nil && *p > 100 {
		return nil, fmt.Errorf("switch_tolerance_percent %d exceeds 100", *p)
	}
	cfg, hp := resolveMutableAutoSelectOptions(options)
	history := service.FromContext[adapter.AutoSelectHistoryStorage](ctx)
	if history == nil {
		history = adapter.NewAutoSelectHistoryStorage()
	}
	ctx, cancel := context.WithCancel(ctx)
	out := &MutableAutoSelect{
		Adapter:      outbound.NewAdapter(constant.TypeMutableAutoSelect, tag, []string{"tcp", "udp"}, nil),
		ctx:          ctx,
		cancel:       cancel,
		outboundMgr:  service.FromContext[A.OutboundManager](ctx),
		connMgr:      service.FromContext[A.ConnectionManager](ctx),
		logger:       logger,
		tags:         append([]string(nil), options.Outbounds...),
		urlOverrides: maps.Clone(options.URLOverrides),
		defaultURL:   options.URL,
		histories:    make(map[string]*localHistory),
		cfg:          cfg,
		hist:         hp,
		history:      history,
		exhaustionCh: make(chan struct{}, 1),
	}
	if slogger, ok := logger.(lLog.SLogger); ok {
		out.logger = slogger.WithAttrs(slog.String("mutableautoselect_group", tag))
	}
	out.initProbeState()
	out.registerProbePauseCallback()
	out.SetProbeTimeouts(options.ProbeTimeoutsMs)
	return out, nil
}

// SetProbeTimeouts replaces the per-protocol probe timeout overrides; see
// option.MutableAutoSelectOutboundOptions.ProbeTimeoutsMs. Probes already
// running keep the timeout they started with.
func (s *MutableAutoSelect) SetProbeTimeouts(timeoutsMs map[string]uint32) {
	overrides := make(map[string]time.Duration, len(timeoutsMs))
	for typ, ms := range timeoutsMs {
		d := time.Duration(ms) * time.Millisecond
		if d < minProbeTimeoutOverride || d > maxProbeTimeoutOverride {
			s.logger.WarnContext(s.ctx, "ignoring probe timeout override for "+typ+": "+d.String())
			continue
		}
		overrides[typ] = d
	}
	s.probeTimeouts.Store(&overrides)
}

// probeTimeoutHinter is an outbound whose own configuration sets its probe
// timeout, where its type alone cannot: twiddle2 needs longer only in the
// mode that takes turns. A nonzero hint replaces the type's built-in timeout.
type probeTimeoutHinter interface {
	ProbeTimeoutHint() time.Duration
}

// behaviorOf is behavior for out, with out's own probe timeout hint, if any,
// in place of its type's built-in timeout. The group's overrides still win.
func (s *MutableAutoSelect) behaviorOf(out A.Outbound) protocolBehavior {
	var hint time.Duration
	// Cast sees through wrappers such as clientcontext's.
	if h, ok := common.Cast[probeTimeoutHinter](out); ok {
		hint = h.ProbeTimeoutHint()
	}
	return s.behaviorWith(out.Type(), hint)
}

// behavior is behaviorFor with the group's probe timeout overrides applied.
func (s *MutableAutoSelect) behavior(outboundType string) protocolBehavior {
	return s.behaviorWith(outboundType, 0)
}

func (s *MutableAutoSelect) behaviorWith(outboundType string, hint time.Duration) protocolBehavior {
	beh := behaviorFor(outboundType)
	if hint > 0 && !beh.excludeFromPool {
		beh.probeTimeout = hint
	}
	if p := s.probeTimeouts.Load(); p != nil {
		if d, ok := (*p)[outboundType]; ok && !beh.excludeFromPool {
			beh.probeTimeout = d
		}
	}
	return beh
}

// Start resolves every configured tag to an outbound atomically: a missing
// tag aborts without partially populating s.members.
func (s *MutableAutoSelect) Start() error {
	err := s.start()
	if err != nil {
		// sing-box doesn't Close an outbound whose start fails at runtime.
		s.unregisterProbePauseCallback()
	}
	return err
}

func (s *MutableAutoSelect) start() error {
	s.access.Lock()
	defer s.access.Unlock()

	if len(s.tags) == 0 {
		return nil
	}

	loaded := make(map[string]A.Outbound, len(s.tags))
	for _, tag := range s.tags {
		o, found := s.outboundMgr.Outbound(tag)
		if !found {
			return fmt.Errorf("outbound %s not found", tag)
		}
		loaded[tag] = o
	}
	for tag, o := range loaded {
		s.addMemberLocked(tag, o)
	}
	return nil
}

// addMemberLocked makes out tag's member, with its history restored and its
// probe state ready.
func (s *MutableAutoSelect) addMemberLocked(tag string, out A.Outbound) {
	state := s.members[tag]
	if state == nil {
		s.nextMembershipID++
		state = &memberState{membershipID: s.nextMembershipID}
		s.members[tag] = state
	}
	state.outbound = out
	s.hydrateHistoryLocked(tag)
}

// PostStart is idempotent. Background probing starts on the first dial or
// listen.
func (s *MutableAutoSelect) PostStart() error {
	s.access.Lock()
	if s.started {
		s.access.Unlock()
		return nil
	}
	s.started = true
	s.lastActive = time.Now()
	s.access.Unlock()
	s.CheckOutbounds()
	return nil
}

func (s *MutableAutoSelect) Close() error {
	s.closeOnce.Do(func() {
		s.cancel()
		s.access.Lock()
		s.closeProbesLocked()
		close(s.exhaustionCh)
		s.access.Unlock()
		s.unregisterProbePauseCallback()
	})
	return nil
}

// InterfaceUpdated invalidates ordinary probes and requests replacements while probing is active.
func (s *MutableAutoSelect) InterfaceUpdated(ctx context.Context) {
	s.access.Lock()
	defer s.access.Unlock()
	if s.isClosed() {
		return
	}
	s.advanceNetworkLocked()
	s.logger.Debug("interface updated: generation=" + strconv.FormatUint(s.networkGeneration.Load(), 10) +
		"; new era; probes canceled, confirmations, outage suspicion, release cooldowns and trials reset")
	s.dispatchProbesLocked()
}

// paused reports whether the device or network is paused.
func (s *MutableAutoSelect) paused() bool {
	pm := service.FromContext[pause.Manager](s.ctx)
	return pm != nil && (pm.IsDevicePaused() || pm.IsNetworkPaused())
}

// pausingLocked reports whether the device or network is paused or the wake
// is still being handled: the pause manager clears its flag before the
// wake's callback, which clears pausedSince, runs.
func (s *MutableAutoSelect) pausingLocked() bool {
	return s.paused() || !s.pausedSince.IsZero()
}

// supportedNetwork reports whether the group sets up conns on network.
func supportedNetwork(network string) bool {
	return network == N.NetworkTCP || network == N.NetworkUDP
}

// Now reports the current selection, TCP preferred, UDP fallback. Single
// representative tag for telemetry; not a per-network route — TCP and UDP
// select independently, and either may change between dials.
func (s *MutableAutoSelect) Now() string {
	if t := s.selected(N.NetworkTCP); t != "" {
		return t
	}
	return s.selected(N.NetworkUDP)
}

func (s *MutableAutoSelect) All() []string {
	s.access.Lock()
	defer s.access.Unlock()
	out := make([]string, len(s.tags))
	copy(out, s.tags)
	return out
}

func (s *MutableAutoSelect) Add(tags ...string) (n int, err error) {
	s.access.Lock()
	defer s.access.Unlock()
	if s.isClosed() {
		return 0, adapter.ErrGroupClosed
	}
	var missing, added []string
	for _, tag := range tags {
		if s.members[tag] != nil {
			continue
		}
		// A tag may be in s.tags without a members entry after a partial
		// init failure. Don't re-append in that case.
		alreadyListed := slices.Contains(s.tags, tag)
		o, found := s.outboundMgr.Outbound(tag)
		if !found {
			missing = append(missing, tag)
			continue
		}
		s.addMemberLocked(tag, o)
		if !alreadyListed {
			s.tags = append(s.tags, tag)
		}
		added = append(added, tag)
		n++
	}
	if len(added) > 0 {
		s.requestProbesLocked(added, probeIfStale, false)
		s.notifyProbesLocked()
		s.dispatchProbesLocked()
	}
	if len(missing) > 0 {
		return n, fmt.Errorf("%d outbounds not found: %v", len(missing), missing)
	}
	return n, nil
}

func (s *MutableAutoSelect) Remove(tags ...string) (n int, err error) {
	s.access.Lock()
	defer s.access.Unlock()
	if s.isClosed() {
		return 0, adapter.ErrGroupClosed
	}
	removed := make(map[string]struct{}, len(tags))
	for _, tag := range tags {
		state := s.members[tag]
		if state == nil {
			continue
		}
		if attempt := s.inFlightProbes[state.outbound]; attempt != nil && attempt.tag == tag {
			s.cancelProbeLocked(attempt)
		}
		s.untrackConnsLocked(tag)
		// Its evidence, a pending move to it included, is about this
		// membership only.
		s.evidenceLocked().Forget(tag)
		delete(s.members, tag)
		delete(s.urlOverrides, tag)
		delete(s.histories, tag)
		if s.history != nil {
			s.history.Delete(tag)
		}
		s.clearSelectionLocked(tag)
		// So are decisions waiting on it.
		if s.pendingConfirmedFailure.tag == tag {
			s.pendingConfirmedFailure.tag = ""
		}
		if s.afterOutage.tag == tag {
			s.afterOutage.tag = ""
		}
		removed[tag] = struct{}{}
		n++
	}
	if n > 0 {
		// Preserve registration order; rankLocked() ties on first-seen in s.tags.
		s.tags = slices.DeleteFunc(s.tags, func(tag string) bool {
			_, gone := removed[tag]
			return gone
		})
		s.notifyProbesLocked()
		s.dispatchProbesLocked()
	}
	return
}

// SetURLOverrides merges overrides into the per-member callback URL overrides.
// A member whose URL changes is probed against the new URL; until then, its
// history from the old URL still ranks it.
func (s *MutableAutoSelect) SetURLOverrides(overrides map[string]string) {
	s.access.Lock()
	defer s.access.Unlock()
	if s.urlOverrides == nil {
		s.urlOverrides = make(map[string]string, len(overrides))
	}
	for tag, u := range overrides {
		if s.urlOverrides[tag] == u {
			continue
		}
		before := s.probeURLForLocked(tag)
		s.urlOverrides[tag] = u
		// A new token in the same endpoint's URL doesn't change the delay.
		if h, ok := s.peekHistoryLocked(tag); ok && !sameProbeEndpoint(before, s.probeURLForLocked(tag)) {
			h.staleDelays()
		}
		s.requestProbesLocked([]string{tag}, probeForced, false)
	}
	s.notifyProbesLocked()
	s.dispatchProbesLocked()
}

// sameProbeEndpoint reports whether probe URLs a and b differ at most in
// their query.
func sameProbeEndpoint(a, b string) bool {
	ua, errA := url.Parse(a)
	ub, errB := url.Parse(b)
	return errA == nil && errB == nil && ua.Scheme == ub.Scheme && ua.User.String() == ub.User.String() &&
		ua.Host == ub.Host && ua.EscapedPath() == ub.EscapedPath()
}

// PerformUpdateCheck implements [A.URLTestGroup]. Selection is ranked on
// every dial, so there is no cached choice to refresh.
func (s *MutableAutoSelect) PerformUpdateCheck() {}

// ExhaustionSignal returns a receive-only channel that emits when every
// candidate fails a ladder or background probe cycle. Buffers one pending
// signal; an unread signal is replaced by the next emission. Closed on
// group Close so range-loop consumers terminate cleanly.
func (s *MutableAutoSelect) ExhaustionSignal() <-chan struct{} {
	return s.exhaustionCh
}

func (s *MutableAutoSelect) selectionFor(network string) *networkSelection {
	return &s.selections[streakNetFor(network)]
}

// selected returns network's selected tag, or "" if none.
func (s *MutableAutoSelect) selected(network string) string {
	return loadString(&s.selectionFor(network).tag)
}

func loadString(v *atomic.Value) string {
	s, _ := v.Load().(string)
	return s
}

func (s *MutableAutoSelect) probeURLForLocked(tag string) string {
	if u, ok := s.urlOverrides[tag]; ok && u != "" {
		return u
	}
	return s.defaultURL
}

// emitExhaustionLocked requires s.access, which Close holds while closing the
// channel, so the send can't hit a closed channel.
func (s *MutableAutoSelect) emitExhaustionLocked() {
	if s.isClosed() {
		return
	}
	// Drop any unread pending signal; the channel buffers exactly one.
	select {
	case <-s.exhaustionCh:
	default:
	}
	select {
	case s.exhaustionCh <- struct{}{}:
	default:
	}
}

func (s *MutableAutoSelect) isClosed() bool {
	select {
	case <-s.ctx.Done():
		return true
	default:
		return false
	}
}
