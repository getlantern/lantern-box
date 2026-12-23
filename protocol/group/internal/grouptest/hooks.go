package grouptest

import (
	"time"

	"github.com/getlantern/lantern-box/adapter"
)

// MonitorHooks ignores nil callbacks and accepts the monitor's diagnostic state without importing it.
type MonitorHooks[State any] struct {
	OnFailure      func(kind adapter.UserFailureKind, cause error)
	OnError        func(err error, state State, excused bool)
	OnActivity     func(time.Time)
	OnResponse     func(at time.Time, dest string)
	OnUnanswered   func(waitingSince time.Time, dest string)
	OnSlowResponse func()
	OnReset        func()
}

func (h MonitorHooks[State]) Failure(kind adapter.UserFailureKind, cause error, _ time.Time) {
	if h.OnFailure != nil {
		h.OnFailure(kind, cause)
	}
}

func (h MonitorHooks[State]) IOError(err error, state State, excused bool) {
	if h.OnError != nil {
		h.OnError(err, state, excused)
	}
}

func (h MonitorHooks[State]) Activity(at time.Time) {
	if h.OnActivity != nil {
		h.OnActivity(at)
	}
}

func (h MonitorHooks[State]) Response(at time.Time, dest string) {
	if h.OnResponse != nil {
		h.OnResponse(at, dest)
	}
}

func (h MonitorHooks[State]) Unanswered(waitingSince time.Time, dest string, _ time.Time) {
	if h.OnUnanswered != nil {
		h.OnUnanswered(waitingSince, dest)
	}
}

func (MonitorHooks[State]) Closed() {}

func (h MonitorHooks[State]) SlowResponse() {
	if h.OnSlowResponse != nil {
		h.OnSlowResponse()
	}
}

func (MonitorHooks[State]) GraceEnded(string) {}

func (h MonitorHooks[State]) Reset() {
	if h.OnReset != nil {
		h.OnReset()
	}
}
