package recoverysim

import (
	"encoding/json"
	"os"
	"slices"
	"time"
)

type pathState struct {
	at     time.Time
	delays []time.Duration
	up     []bool
	best   byte
}

func (tr *trial) capturePaths(at time.Time) {
	s := pathState{at: at, delays: make([]time.Duration, len(tr.paths)+1), up: make([]bool, len(tr.paths)+1)}
	for _, p := range tr.paths {
		s.delays[p.id] = p.delay()
		_, restored := tr.restoredAt[p.id]
		s.up[p.id] = (!tr.faulted[p.id] || restored) && !p.permanent
		if s.up[p.id] && (s.best == 0 || s.delays[p.id] < s.delays[s.best]) {
			s.best = p.id
		}
	}
	tr.history = append(tr.history, s)
}

type routeMetrics struct {
	MemberChanges     int     `json:"member_changes"`
	ExitChanges       int     `json:"exit_changes"`
	HealthyDepartures int     `json:"healthy_departures"`
	Distinct          int     `json:"distinct_exits"`
	Peak              int     `json:"peak_changes_5m"`
	Returns           int     `json:"return_switches"`
	MinimumMS         int64   `json:"min_residence_ms"`
	BestMS            int64   `json:"time_on_best_ms"`
	ObservedMS        int64   `json:"observed_ms"`
	WeightedUS        float64 `json:"weighted_regret_us"`
}

func (tr *trial) exit(id byte) byte {
	if mapped := tr.sc.exits[id]; mapped != 0 {
		return mapped
	}
	return id
}

// metrics attributes time to the last verified route until the next success or the end of observation.
func (tr *trial) metrics(events []opEvent) routeMetrics {
	var m routeMetrics
	seen := map[byte]bool{}
	var changes []time.Time
	var path, prevExit byte
	since, last := tr.tFault, tr.tFault
	shortest := tr.trialEnd.Sub(since)
	var weight float64
	var observed, best time.Duration
	states := tr.history
	state := states[0]
	add := func(to time.Time) {
		if path != 0 && state.best != 0 && state.up[path] {
			elapsed := to.Sub(last)
			observed += elapsed
			diff := state.delays[path] - state.delays[state.best]
			if diff == 0 {
				best += elapsed
			}
			weight += float64(elapsed) * float64(diff)
		}
		last = to
	}
	advance := func(to time.Time) {
		for len(states) > 1 && !states[1].at.After(to) {
			add(states[1].at)
			states = states[1:]
			state = states[0]
		}
		add(to)
	}
	for _, e := range events {
		if !e.ok || e.end.After(tr.trialEnd) {
			continue
		}
		if e.end.Before(tr.tFault) {
			path = e.egress
			continue
		}
		advance(e.end)
		exit := tr.exit(e.egress)
		seen[exit] = true
		if path != 0 && path != e.egress {
			m.MemberChanges++
			old := tr.exit(path)
			if old != exit {
				seen[old] = true
				m.ExitChanges++
				if state.up[path] {
					m.HealthyDepartures++
				}
				if prevExit == exit {
					m.Returns++
				}
				prevExit = old
				shortest = min(shortest, e.end.Sub(since))
				since = e.end
				changes = append(changes, e.end)
				for e.end.Sub(changes[0]) >= 5*time.Minute {
					changes = changes[1:]
				}
				m.Peak = max(m.Peak, len(changes))
			}
		}
		if path == 0 {
			since = e.end
		}
		path = e.egress
	}
	advance(tr.trialEnd)
	if path != 0 {
		seen[tr.exit(path)] = true
		m.MinimumMS = min(shortest, tr.trialEnd.Sub(since)).Milliseconds()
	}
	m.Distinct = len(seen)
	m.BestMS, m.ObservedMS = best.Milliseconds(), observed.Milliseconds()
	if observed > 0 {
		m.WeightedUS = weight / float64(observed) / float64(time.Microsecond)
	}
	return m
}

type report struct {
	Workload      string `json:"workload"`
	LandingBest   bool   `json:"landed_best"`
	SettledBest   bool   `json:"settled_best"`
	FinalRegretUS int64  `json:"final_regret_us"`

	Scenario          string   `json:"scenario"`
	Seed              uint64   `json:"seed"`
	Verdict           string   `json:"verdict"`
	Reason            string   `json:"reason,omitempty"`
	Measured          bool     `json:"measured"`
	Incumbent         string   `json:"incumbent,omitempty"`
	Faulted           []string `json:"faulted,omitempty"`
	RecoveryTrial     bool     `json:"recovery_trial"`
	RecoveryMS        *int64   `json:"recovery_ms"`
	Failures          int      `json:"failures"`
	StabilityFailures int      `json:"stability_failures"`
	Stale             int      `json:"stale_tries"`
	Walk              int      `json:"outage_walk"`
	Release           string   `json:"release,omitempty"`
	Landed            string   `json:"landed,omitempty"`
	Settled           string   `json:"settled,omitempty"`
	Best              string   `json:"best,omitempty"`
	Sustained         bool     `json:"sustained_best"`
	AllChanges        int      `json:"all_exit_changes"`
	Peer              *report  `json:"udp,omitempty"`
	routeMetrics
}

// tag is the tag of the path with the given id, or "" for 0.
func (tr *trial) tag(id byte) string {
	if id == 0 {
		return ""
	}
	return tr.paths[id-1].Tag()
}

func (tr *trial) describe(r result) report {
	row := report{
		Workload: tr.sc.work.String(), Verdict: r.verdict, Reason: r.reason, Measured: r.measured, RecoveryTrial: r.recoveryTrial,
		Failures: r.failsAfter, StabilityFailures: r.stabilityFails, Stale: r.staleTries, Walk: r.walk,
		Release: r.release, Landed: tr.tag(r.landed), Settled: tr.tag(r.settled), Best: tr.tag(r.best),
		LandingBest: r.landedBest, SettledBest: r.settledBest, FinalRegretUS: r.regret.Microseconds(),
		Sustained: r.sustained, routeMetrics: r.metrics,
	}
	if tr.incumbent != nil {
		row.Incumbent = tr.incumbent.Tag()
	}
	for id := range tr.faulted {
		row.Faulted = append(row.Faulted, tr.tag(id))
	}
	slices.Sort(row.Faulted)
	if r.measured && r.recovery >= 0 && r.recoveryTrial {
		ms := r.recovery.Milliseconds()
		row.RecoveryMS = &ms
	}
	events := tr.j.snapshot()
	var prev byte
	for _, e := range events {
		if !e.ok || !tr.trialEnd.IsZero() && e.end.After(tr.trialEnd) {
			continue
		}
		exit := tr.exit(e.egress)
		if prev != 0 && prev != exit {
			row.AllChanges++
		}
		prev = exit
	}
	return row
}

func writeResults(path string, ids []string, results map[string][]result) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	enc := json.NewEncoder(f)
	for _, id := range ids {
		for _, r := range results[id] {
			row := r.row
			row.Scenario, row.Seed = id, r.seed
			if row.Peer != nil {
				row.Peer.Scenario, row.Peer.Seed = id, r.seed
			}
			if err := enc.Encode(row); err != nil {
				f.Close()
				return err
			}
		}
	}
	return f.Close()
}
