package recoverysim

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func trialFile(t *testing.T, rows ...report) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "trials.jsonl")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	enc := json.NewEncoder(f)
	for _, row := range rows {
		if err := enc.Encode(row); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestCompareVerdicts(t *testing.T) {
	pass := report{Scenario: "X", Workload: "short", Seed: 1, Verdict: "pass"}
	fail := pass
	fail.Verdict = "acceptance_failure"
	harness := fail
	harness.Verdict = "harness_failure"
	integrity := fail
	integrity.Reason = "integrity: replay"
	for _, tc := range []struct {
		name                 string
		before, after        report
		lost, gained, issues int
	}{
		{"existing failure", fail, fail, 0, 0, 0},
		{"fixed", fail, pass, 0, 1, 0},
		{"regression", pass, fail, 1, 0, 0},
		{"broken baseline", harness, pass, 0, 1, 1},
		{"broken candidate", fail, harness, 0, 0, 1},
		{"integrity", fail, integrity, 0, 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, err := compareRuns(trialFile(t, tc.before), trialFile(t, tc.after))
			if err != nil {
				t.Fatal(err)
			}
			if len(c.lost) != tc.lost || len(c.gained) != tc.gained || len(c.issues) != tc.issues || c.failed() != (tc.lost+tc.issues > 0) {
				t.Fatal(c.String())
			}
		})
	}
}

func TestCompareRejectsUnmatchedTrials(t *testing.T) {
	row := report{Scenario: "A", Seed: 1, Workload: "short", Verdict: "pass"}
	other := row
	other.Seed++
	invalid := row
	invalid.Verdict = "unknown"
	baseline := trialFile(t, row)
	for _, path := range []string{trialFile(t), trialFile(t, row, row), trialFile(t, other), trialFile(t, row, other), trialFile(t, invalid)} {
		if _, err := compareRuns(baseline, path); err == nil {
			t.Errorf("accepted %s", path)
		}
	}
}

func TestCompareChurnAndRecovery(t *testing.T) {
	ms := int64(125)
	a := report{Scenario: "F05", Seed: 1, Workload: "short", Verdict: "pass", Measured: true, RecoveryTrial: true, RecoveryMS: &ms}
	peer := a
	peer.Workload = "udp"
	a.Peer = &peer
	b := a
	changed := peer
	changed.ExitChanges, changed.Peak, changed.AllChanges = 2, 2, 3
	changed.Landed, changed.LandingBest, changed.Sustained = "b", true, true
	changed.Incumbent = "other"
	b.Peer = &changed
	control := report{Scenario: "control", Seed: 1, Workload: "short", Verdict: "pass", Measured: true}
	c, err := compareRuns(trialFile(t, a, control), trialFile(t, control, b))
	if err != nil {
		t.Fatal(err)
	}
	if c.failed() || c.moreExits != 1 || c.higherPeak != 1 || c.changedPaths != 1 || c.current.exits != 2 || c.current.allExits != 3 ||
		c.current.best != 1 || c.current.sustained != 1 || len(c.current.times) != 2 || c.current.missing != 0 {
		t.Fatal(c.String())
	}
	changed.RecoveryMS = nil
	changed.Reason = "integrity: bad datagram"
	c, err = compareRuns(trialFile(t, a), trialFile(t, b))
	if err != nil {
		t.Fatal(err)
	}
	if !c.failed() || c.current.missing != 1 || !strings.Contains(c.String(), "125ms/unrecovered/unrecovered") {
		t.Fatal(c.String())
	}
}
