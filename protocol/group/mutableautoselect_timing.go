package group

import (
	"time"

	"github.com/getlantern/lantern-box/protocol/group/internal/ledger"
)

// ledgerRules returns the rules a group judges its members' traffic by, with
// window as the user-failure window.
func ledgerRules(window time.Duration) ledger.Rules {
	return ledger.Rules{
		Limit:          consecutiveUserFailureLimit,
		Window:         window,
		UDPRetryWindow: udpRetryWindow,
		Fresh:          probeFreshnessWindow,
		Lateness:       reportLateness,
		HoldOff:        streakSwitchCooldown,
	}
}

const (
	defaultConsecutiveFailLimit     = 3
	defaultSoftFailLimit            = 2
	defaultUserFailureWindow        = 5 * time.Minute
	defaultUserFailureDedupeWindow  = 45 * time.Second
	defaultDataPlaneIdle            = 60 * time.Second
	defaultDataPlaneProvedReadBytes = 4096
	defaultMaxPersistedAge          = 15 * time.Minute
	// Recovery requires a successful probe after this duration, not just elapsed time.
	recoveryGateMinDuration = 5 * time.Minute
	// switchPenaltyAltFactor is the ratio at which the best alternative
	// is considered "much slower" than the candidate under evaluation.
	// When best_alt_delay > self_delay * this factor, the demote rule
	// requires twice as many failures before hard-demoting — switching
	// the user from a fast member onto a much slower one should need
	// more evidence than switching between two similar-latency members.
	switchPenaltyAltFactor = 3
	// consecutiveUserFailureLimit is the failure streak that soft-demotes a
	// member and releases it as the selection.
	consecutiveUserFailureLimit = 2
	// streakSwitchCooldown spaces releases for consecutive failures on one
	// network: two failures in a row also happen by chance on a member that
	// mostly works, and releasing on each pair walks the selection across
	// working members.
	streakSwitchCooldown = 5 * time.Minute
	// longStreak releases a selection within streakSwitchCooldown: twice
	// what a chance pair of failures makes.
	longStreak = 2 * consecutiveUserFailureLimit
	// udpRetryWindow bounds the gap between the starts of consecutive failed
	// UDP exchanges: an app recovering from a dead relay retries within
	// seconds (a resolver's or WireGuard handshake's 5s), while a one-way
	// keepalive typically repeats every 10s or more.
	udpRetryWindow = 7 * time.Second
)

const probeFreshnessWindow = 30 * time.Second

// reportLateness bounds how long after its I/O an outcome is reported; the
// latest report path, a lost transport's charge, waits failureSettle.
const reportLateness = 10 * time.Second

const (
	defaultProbeConcurrency = 6
	// Sized for probe delays that exclude connection setup; a larger floor
	// would override switchTolerancePercent at typical delays.
	defaultSwitchTolerance                = 100 * time.Millisecond
	defaultSwitchTolerancePercent         = 30
	defaultConfirmedFailureSwitchCooldown = time.Minute
)

// Defaults of the following options, used when an option is unset:
// BackgroundIntervalSeconds, the background probe cadence while the group is
// in use; IdleThresholdSeconds, the inactivity before periodic probing stops;
// LadderTotalBudgetSeconds, the bound on a ladder evaluation; and
// LadderCooldownSeconds, the minimum time after a ladder run before another.
const (
	defaultBackgroundInterval = 180 * time.Second
	defaultIdleThreshold      = 900 * time.Second
	defaultLadderTotalBudget  = 15 * time.Second
	defaultLadderCooldown     = time.Minute
)

// probeWatchdogMargin is how long past its probe timeout an attempt's
// watchdog fires (probeBound).
const probeWatchdogMargin = 5 * time.Second

const defaultProbeTimeout = 3000 * time.Millisecond

// trialSetupTimeout bounds a trial's setup through a regular member, whatever
// its protocol's probe timeout or an override: the setup is only the dial, a
// fraction of the round trip a probe fits in defaultProbeTimeout. A first
// dial that must also discover how to connect, as Outline's strategy search
// does, can outlast it and fail that one trial. It must stay short enough that
// a dead trial member leaves the selection about 2s of an app's 5s connect
// timeout.
const trialSetupTimeout = 3000 * time.Millisecond

// Probe timeout overrides outside these bounds are ignored: shorter fails a
// healthy member before a handshake can finish, longer holds up a probe wave.
const (
	minProbeTimeoutOverride = 250 * time.Millisecond
	maxProbeTimeoutOverride = 60 * time.Second
)

const lastResortSuccessFreshness = 5 * time.Minute

// earlyConfirmCooldown spaces early confirmations of one member: a member
// that failed is moved off within one, and repeating them on a member that
// passed, or through an outage, only adds probes and probe failures.
const earlyConfirmCooldown = 30 * time.Second

// confirmStrikeWindow bounds the gap between the two consecutive failed
// confirmations that switch TCP selection.
const confirmStrikeWindow = 30 * time.Second

// failureSettle is how long a failure that may be the device's own waits
// before it is charged: a device losing its network tears down its members'
// transports up to a second before sing-box pauses the network, and a conn
// begun before a pause or a network change is no longer charged.
const failureSettle = 3 * time.Second

// Five seconds is a provisional margin below the default 10s DNS/NTP/STUN idle
// timeout. Delayed resets after partial replies can also be excused.
const defaultDataPlaneResetQuiet = 5 * time.Second

const defaultFirstResponseTimeout = 10 * time.Second

// earlyConfirmAfter is how long a TCP conn waits for its first response
// before its member is probed. Long before a caller gives up, it is long
// enough that a healthy member has usually answered.
const earlyConfirmAfter = 1500 * time.Millisecond

// defaultUDPUnansweredAfter is how long a UDP handle may wait for its first
// datagram before it counts as unanswered. A UDP exchange is answered within
// a round trip or two, and a handle often stays open long after its caller
// gave up, so the wait is judged while the handle is open.
const defaultUDPUnansweredAfter = 1500 * time.Millisecond

// A UDP handle that has had replies, once reported unanswered, is reported
// again only once it has had no reply for udpRepeatSilence since the send it
// first waited on: longer than RTCP's 5s report interval, randomized up to
// 7.5s, so a held call whose only replies are RTCP reports isn't taken for a
// dead relay. A handle whose replies have been slower waits twice the longest
// delay one took, up to udpUnansweredMax. Its first report isn't delayed, so
// an app's retry still starts an exchange of its own, which chains with it.
const (
	udpRepeatSilence = 8 * time.Second
	udpUnansweredMax = 15 * time.Second
)

// defaultUnansweredAfter is how long a conn must have waited, for its first
// response or for more data, before a local close counts as the caller giving
// up on it. Shorter waits are as likely to be a caller abandoning a request
// for its own reasons.
const defaultUnansweredAfter = 2 * time.Second

// answerNotifyInterval spaces the answers a UDP handle passes on to the
// group, other than the first from each of up to maxNotifiedSources sources.
// It is below defaultUDPUnansweredAfter, so a reply after an unanswered report
// is always passed on.
const answerNotifyInterval = time.Second

// dataActivityInterval is the precision noteDataActivity records data-plane
// traffic at.
const dataActivityInterval = time.Second

// replacementProbeWait bounds how long a dial waits for the probes deciding
// where a failing selection is released to.
const replacementProbeWait = 2 * time.Second

// Bounds on how long a release waits, once a member passed, for members
// ranked above it whose probes are still requested or running: each is given,
// from its probe's start, its latest pass's dial and handshake time plus
// replacementWaitFactor times its median delay, at least
// replacementWaitFloor, and none past replacementWaitMax from the first
// evaluation of the release that found a member to go to, or from the end
// of the latest pause if later. A TCP release is evaluated as a dial comes,
// so no dial waits past that. A real member's slow probes run about thrice
// its median delay.
const (
	replacementWaitFactor = 4
	replacementWaitFloor  = 250 * time.Millisecond
	replacementWaitMax    = time.Second
)

// pausedReleaseHold bounds how long a pause holds a release waiting on
// probes, which can't run while paused: long enough for a network handover
// to finish, but a pause can stay latched while traffic still flows, and a
// failing selection shouldn't be kept for all of it.
const pausedReleaseHold = 5 * time.Second

// trialInterval spaces trials of user traffic on another member.
const trialInterval = 2 * time.Second

// trialRetryAfter spaces the trial after one that failed, doubling with each
// further failure up to trialRetryMax. A failed trial most likely means every
// member is down, so trials back off rather than stop: one made as the network
// returns only takes a request off the selection, but stopping outright would
// strand traffic when another member works.
const (
	trialRetryAfter = 30 * time.Second
	trialRetryMax   = 5 * time.Minute
)

// trialSpacing returns how long trials wait between them after failures
// failed ones: trialInterval after none.
func trialSpacing(failures int) time.Duration {
	if failures == 0 {
		return trialInterval
	}
	// Bounded so the shift can't overflow.
	return min(trialRetryAfter<<min(failures-1, 8), trialRetryMax)
}

// outageRecheckInterval spaces the probes that look for the end of a
// suspected outage for its first outageRecheckSteady, then doubles up to
// outageRecheckMax. Without them only the periodic cycle, minutes apart,
// would notice a member coming back while the selection stays down; most
// outages end within the first minute, and past it a device left on a
// network with no internet would spend its radio and battery on them.
const (
	outageRecheckInterval = 5 * time.Second
	outageRecheckSteady   = 90 * time.Second
	outageRecheckMax      = 2 * time.Minute
)
