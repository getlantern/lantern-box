package dataplane

import (
	"time"
)

// FreshnessWindow bounds the age of probe and read timeout evidence.
const FreshnessWindow = 30 * time.Second

// ResetQuiet excuses resets after an idle read before typical DNS and STUN timeouts.
const ResetQuiet = 5 * time.Second

// EarlyConfirmAfter allows a confirmation probe before a caller abandons a slow first response.
const EarlyConfirmAfter = 1500 * time.Millisecond

const (
	// UDPRepeatSilence exceeds the randomized RTCP interval to protect idle calls.
	UDPRepeatSilence = 8 * time.Second
	// UDPUnansweredMax caps the grace period for peers with slow replies.
	UDPUnansweredMax = 15 * time.Second
)

// UnansweredAfter excludes short waits caused by callers abandoning their own requests.
const UnansweredAfter = 2 * time.Second

// AnswerNotifyInterval limits repeat UDP notifications while allowing replies before the next unanswered report.
const AnswerNotifyInterval = time.Second

const (
	// DefaultIdle is the quiet period before a proven connection can stall.
	DefaultIdle = 60 * time.Second
	// DefaultProvedReadBytes excludes streams that have only exchanged small handshake messages.
	DefaultProvedReadBytes = 4096
)
