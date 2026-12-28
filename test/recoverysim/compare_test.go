package recoverysim

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
)

type trialKey struct {
	scenario string
	seed     uint64
}

func readReports(path string) (map[trialKey]report, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	rows := make(map[trialKey]report)
	dec := json.NewDecoder(f)
	for {
		var r report
		err := dec.Decode(&r)
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		key := trialKey{r.Scenario, r.Seed}
		if _, ok := rows[key]; ok {
			return nil, fmt.Errorf("%s: duplicate trial %s seed %d", path, r.Scenario, r.Seed)
		}
		for row := &r; row != nil; row = row.Peer {
			if row.Scenario == "" || row.Scenario != key.scenario || row.Seed != key.seed || row.Workload == "" ||
				(row.Verdict != "pass" && row.Verdict != "acceptance_failure" && row.Verdict != "harness_failure") {
				return nil, fmt.Errorf("%s: invalid trial %s seed %d", path, r.Scenario, r.Seed)
			}
		}
		rows[key] = r
	}
	if len(rows) == 0 {
		return nil, fmt.Errorf("%s: no trials", path)
	}
	return rows, nil
}

type runStats struct {
	passed, harness, integrity                              int
	exits, allExits, peak, best, landed, sustained, missing int
	times                                                   []int64
}

func (s *runStats) add(r report) {
	if r.Verdict == "pass" {
		s.passed++
	}
	if r.Verdict == "harness_failure" {
		s.harness++
	}
	for row := &r; row != nil; row = row.Peer {
		if strings.Contains(row.Reason, "integrity") {
			s.integrity++
		}
		if !row.Measured {
			continue
		}
		s.exits += row.ExitChanges
		s.allExits += row.AllChanges
		s.peak = max(s.peak, row.Peak)
		if row.RecoveryTrial {
			if row.RecoveryMS == nil {
				s.missing++
			} else {
				s.times = append(s.times, *row.RecoveryMS)
			}
		}
		if row.Landed != "" {
			s.landed++
			if row.LandingBest {
				s.best++
			}
			if row.Sustained {
				s.sustained++
			}
		}
	}
}

func (s runStats) String() string {
	slices.Sort(s.times)
	percentile := func(p int) string {
		n := len(s.times) + s.missing
		if n == 0 {
			return "-"
		}
		i := (n*p+99)/100 - 1
		if i >= len(s.times) {
			return "unrecovered"
		}
		return fmt.Sprintf("%dms", s.times[i])
	}
	return fmt.Sprintf("passed=%d harness=%d integrity=%d recovery(p50/p95/p100)=%s/%s/%s unrecovered=%d exits=%d including-warmup=%d peak/5m=%d landed-best=%d/%d sustained-best=%d/%d",
		s.passed, s.harness, s.integrity, percentile(50), percentile(95), percentile(100), s.missing, s.exits, s.allExits, s.peak, s.best, s.landed, s.sustained, s.landed)
}

type comparison struct {
	base, current                               runStats
	trials, moreExits, higherPeak, changedPaths int
	lost, gained, issues                        []string
}

func (c comparison) failed() bool { return len(c.lost) > 0 || len(c.issues) > 0 }

func (c comparison) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "matched=%d newly-failing=%d newly-passing=%d more-exits=%d higher-peak=%d different-paths=%d\n", c.trials, len(c.lost), len(c.gained), c.moreExits, c.higherPeak, c.changedPaths)
	fmt.Fprintf(&b, "base      %s\ncandidate %s\n", c.base, c.current)
	for _, group := range []struct {
		label string
		rows  []string
	}{{"ERROR", c.issues}, {"LOST", c.lost}, {"GAINED", c.gained}} {
		slices.Sort(group.rows)
		for _, row := range group.rows {
			fmt.Fprintln(&b, group.label, row)
		}
	}
	return b.String()
}

func compareRuns(baseline, candidate string) (comparison, error) {
	var c comparison
	base, err := readReports(baseline)
	if err != nil {
		return c, err
	}
	current, err := readReports(candidate)
	if err != nil {
		return c, err
	}
	if len(base) != len(current) {
		return c, fmt.Errorf("trial count mismatch: base %d, candidate %d", len(base), len(current))
	}
	for key, a := range base {
		b, ok := current[key]
		if !ok || a.Workload != b.Workload || (a.Peer == nil) != (b.Peer == nil) {
			return c, fmt.Errorf("missing or mismatched candidate trial %s seed %d", key.scenario, key.seed)
		}
		c.trials++
		c.base.add(a)
		c.current.add(b)
		id := fmt.Sprintf("%s seed %d", key.scenario, key.seed)
		switch {
		case a.Verdict == "pass" && b.Verdict != "pass":
			c.lost = append(c.lost, id+" "+b.Reason)
		case a.Verdict != "pass" && b.Verdict == "pass":
			c.gained = append(c.gained, id+" "+a.Reason)
		}
		more, higher, changed := false, false, false
		for x, y := &a, &b; x != nil; x, y = x.Peer, y.Peer {
			if y == nil || x.Workload != y.Workload || (x.Peer == nil) != (y.Peer == nil) {
				return c, fmt.Errorf("workload mismatch for %s", id)
			}
			for side, row := range map[string]*report{"base": x, "candidate": y} {
				if row.Verdict == "harness_failure" || strings.Contains(row.Reason, "integrity") {
					c.issues = append(c.issues, fmt.Sprintf("%s %s %s %s", side, id, row.Workload, row.Reason))
				}
			}
			more = more || y.ExitChanges > x.ExitChanges
			higher = higher || y.Peak > x.Peak
			changed = changed || x.Incumbent != y.Incumbent || !slices.Equal(x.Faulted, y.Faulted)
		}
		if more {
			c.moreExits++
		}
		if higher {
			c.higherPeak++
		}
		if changed {
			c.changedPaths++
		}
	}
	return c, nil
}
