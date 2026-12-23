package autoselect

import (
	"cmp"
	"time"

	"github.com/getlantern/lantern-box/option"
	"github.com/getlantern/lantern-box/protocol/group/internal/dataplane"
)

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
	throughputRecovery             bool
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
		dataPlaneIdle:                  cmp.Or(time.Duration(o.DataPlaneIdleSeconds)*time.Second, dataplane.DefaultIdle),
		dataPlaneFirstResponseTimeout:  defaultFirstResponseTimeout,
		dataPlaneProvedRead:            cmp.Or(uint64(o.DataPlaneProvedReadBytes), dataplane.DefaultProvedReadBytes),
		throughputRecovery:             o.ThroughputRecovery,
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
