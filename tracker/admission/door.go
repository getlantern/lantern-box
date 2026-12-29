package admission

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric"
)

// doorState is who may open new flows. lantern-cloud reads it as the metric
// proxy.door.state, and assigns a proxy that is not open to nobody new.
type doorState int32

const (
	open        doorState = iota // everyone
	closedToNew                  // the clients on the proxy
	closedToAll                  // nobody
)

func (s doorState) String() string {
	return [...]string{"open", "closed to newcomers", "closed to every new flow"}[s]
}

// thresholds are shares of a memory. Between reopen and closeAt a door that is
// closed stays closed.
type thresholds struct{ reopen, closeAt, stop float64 }

const never = 2

var (
	// Clients on the proxy use more after the door closes; what is above
	// closeAt is theirs.
	ownThresholds = thresholds{0.62, 0.70, 0.90}
	// Of a host that runs the proxy in a container, next to others. It never
	// closes the door to the clients on the proxy: the memory is mostly other
	// proxies', and all of them would turn their clients away at once.
	hostThresholds = thresholds{0.80, 0.85, never}
)

const (
	// hostReserve is the share of its memory a host without containers needs
	// free: earlyoom kills the proxy under 10%.
	hostReserve = 0.08
	// stopMargin is how far under stop memory has to be before the clients on
	// the proxy may open flows again.
	stopMargin = 0.05
	// maxFailures is after how many failed readings in a row the door opens:
	// a proxy that cannot tell how full it is must not stay shut.
	maxFailures = 30
	// returnWindow is how long after its start a proxy lets everyone in while
	// only its host is full. It does not know yet who was on it before it was
	// restarted. It reports itself closed, so nobody new is sent to it.
	returnWindow = 10 * time.Minute
)

func (th thresholds) next(cur doorState, used float64) doorState {
	switch {
	case used >= th.stop, cur == closedToAll && used >= th.stop-stopMargin:
		return closedToAll
	case used >= th.closeAt, cur != open && used >= th.reopen:
		return closedToNew
	}
	return open
}

// memory is the used share of what the proxy can run out of: the limit of its
// container and the container's host or, with no container, its host alone.
type memory struct{ own, host float64 }

func (m memory) next(cur doorState) doorState {
	return max(ownThresholds.next(cur, m.own), hostThresholds.next(cur, m.host))
}

// admitBy is the state to admit flows by when the door's is state and the
// proxy has been up for age.
func (m memory) admitBy(state doorState, age time.Duration) doorState {
	if age < returnWindow && m.own < ownThresholds.closeAt {
		return open
	}
	return state
}

// readMemory reads the host's memory from proc and the container's from
// cgroup, where a container finds its own cgroup (v2).
func readMemory(proc, cgroup string) (memory, error) {
	info, err := os.ReadFile(filepath.Join(proc, "meminfo"))
	if err != nil {
		return memory{}, err
	}
	total, available := field(info, "MemTotal:"), field(info, "MemAvailable:")
	if total == 0 {
		return memory{}, errors.New("no MemTotal in meminfo")
	}
	host := 1 - available/total

	content, err := os.ReadFile(filepath.Join(cgroup, "memory.max"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return memory{}, err
	}
	limit, err := strconv.ParseFloat(string(bytes.TrimSpace(content)), 64)
	if err != nil || limit >= total*1024 {
		// No cgroup, or "max": the host is the limit.
		return memory{own: host / (1 - hostReserve)}, nil
	}
	current, err := os.ReadFile(filepath.Join(cgroup, "memory.current"))
	if err != nil {
		return memory{}, err
	}
	stat, err := os.ReadFile(filepath.Join(cgroup, "memory.stat"))
	if err != nil {
		return memory{}, err
	}
	used, err := strconv.ParseFloat(string(bytes.TrimSpace(current)), 64)
	if err != nil {
		return memory{}, err
	}
	// The kernel drops inactive file cache before it runs out.
	return memory{own: (used - field(stat, "inactive_file")) / limit, host: host}, nil
}

// field returns the number after name on its line, or zero.
func field(content []byte, name string) float64 {
	for line := range bytes.Lines(content) {
		if f := bytes.Fields(line); len(f) > 1 && string(f[0]) == name {
			n, _ := strconv.ParseFloat(string(f[1]), 64)
			return n
		}
	}
	return 0
}

// watch keeps the door until ctx is done.
func (t *Tracker) watch(ctx context.Context) {
	var share atomic.Uint64 // memory.own, as float64 bits
	meter := otel.Meter("lantern-box")
	state, err1 := meter.Int64ObservableGauge("proxy.door.state", metric.WithDescription("Who may open new flows: 0 everyone, 1 the clients on the proxy, 2 nobody"))
	used, err2 := meter.Float64ObservableGauge("proxy.door.memory", metric.WithDescription("Used share of the memory the proxy can run out of"))
	reg, err3 := meter.RegisterCallback(func(_ context.Context, o metric.Observer) error {
		o.ObserveInt64(state, int64(t.reported.Load()))
		o.ObserveFloat64(used, math.Float64frombits(share.Load()))
		return nil
	}, state, used)
	if err := errors.Join(err1, err2, err3); err != nil {
		t.log.Warn("admission: metrics are not reported: ", err)
	} else {
		defer reg.Unregister()
	}

	k := keeper{
		read:    func() (memory, error) { return readMemory("/proc", "/sys/fs/cgroup") },
		release: debug.FreeOSMemory,
	}
	started := time.Now()
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for n := 1; ; n++ {
		select {
		case <-ctx.Done():
			return
		case now := <-tick.C:
			on, was := t.enabled(), doorState(t.reported.Load())
			m, next, err := k.step(was, now)
			if !on {
				next = open
			}
			t.enforce.Store(on)
			t.reported.Store(int32(next))
			t.door.Store(int32(m.admitBy(next, now.Sub(started))))
			share.Store(math.Float64bits(m.own))
			if next != was {
				t.log.Warn(fmt.Sprintf("door: %s -> %s, memory=%.3f host=%.3f err=%v", was, next, m.own, m.host, err))
			}
			if n%60 == 0 {
				t.forgetGone(now)
			}
		}
	}
}

// keeper decides on the door's state.
type keeper struct {
	read    func() (memory, error)
	release func() // collects garbage and returns it to the host

	released time.Time
	failures int
}

// step returns the state after cur. What closed flows held counts as used
// until it is collected, so it collects before it closes the door, and every
// 15 seconds while the door is closed.
func (k *keeper) step(cur doorState, now time.Time) (memory, doorState, error) {
	m, err := k.read()
	since := now.Sub(k.released)
	if err == nil && (m.next(cur) > cur && since >= 5*time.Second || cur != open && since >= 15*time.Second) {
		k.released = now
		k.release()
		m, err = k.read()
	}
	if err != nil {
		if k.failures++; k.failures >= maxFailures {
			cur = open
		}
		return memory{}, cur, err
	}
	k.failures = 0
	return m, m.next(cur), nil
}
