package autoselect

import (
	"sync/atomic"
	"time"

	A "github.com/sagernet/sing-box/adapter"

	"github.com/getlantern/lantern-box/protocol/group/autoselect/internal/ledger"
)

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
	// shortWaitsConfirmedAt is when accumulated short waits last requested a
	// confirmation, which confirmedAt's cooldown doesn't hold back.
	shortWaitsConfirmedAt time.Time
	outcome               *probeOutcome
	recoveryFailure       [2]time.Time
	lastFreeze            time.Time
}

// networkSelection is one network's selected member and the state kept
// about it.
type networkSelection struct {
	freezeBudget freezeBudget
	// tag is the selected member's tag, "" when unset. It changes only under
	// access but is read without it, as by Now(); a stale tag is harmless:
	// the in-pool check in applyStickiness drops it.
	tag atomic.Value // string
	// access protects the selection timestamps.
	since time.Time
	// Only a failure release may restart an expired TCP cooldown.
	lastStreakSwitch time.Time
	// Kept across promotions, or each one would lift the cooldown and allow another trial.
	lastThroughputTrial time.Time
	// throughputSetup is the throughput retry whose dial hasn't returned. It
	// outlasts the selection it was made for, whose removal doesn't end the dial.
	throughputSetup *tcpRetry
	fallbackFrom    ledger.Owner
	fallbackDest    uint64
	// Guarded by access. A first TCP miss can accelerate selection only once per streakSwitchCooldown, even across switches.
	firstMissAt     time.Time
	lastReadTimeout time.Time
	firstMissDest   uint64
	firstMissStart  time.Time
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

func (sel *networkSelection) resetTCPRecovery() {
	sel.firstMissAt, sel.lastReadTimeout = time.Time{}, time.Time{}
	sel.fallbackFrom, sel.fallbackDest = ledger.Owner{}, 0
	sel.trials.retry, sel.trials.shortWaits = nil, nil
	sel.trials.lastRetry = ledger.Owner{}
	sel.trials.destinationTrials = nil
	sel.trials.lastFreezeProbe = time.Time{}
	sel.freezeBudget = freezeBudget{}
}
