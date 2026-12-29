package recoverysim

import (
	"context"
	"encoding/binary"
	"io"
	"math"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func testTrial() *trial {
	tr := &trial{sc: scenario{id: "L-test", work: shortTCP}, j: &journal{paths: 3}, tFault: time.Unix(100, 0), faulted: map[byte]bool{1: true}, switches: &switchTap{w: io.Discard}}
	tr.trialEnd = tr.tFault.Add(recoveryBudget + stabilityWindow)
	for i, spec := range incidentPool()[:3] {
		tr.paths = append(tr.paths, newSimPath(byte(i+1), spec, 1))
	}
	tr.incumbent = tr.paths[0]
	tr.j.add(opEvent{start: tr.tFault.Add(-2 * time.Second), end: tr.tFault.Add(-time.Second), ok: true, egress: 1})
	return tr
}

func TestJudgeLanding(t *testing.T) {
	for _, tc := range []string{"steady", "churn", "late", "corruption", "unknown"} {
		t.Run(tc, func(t *testing.T) {
			tr := testTrial()
			if tc == "corruption" {
				tr.j.add(opEvent{start: tr.tFault, end: tr.tFault.Add(time.Millisecond), err: "integrity"})
			}
			if tc == "unknown" {
				tr.j.add(opEvent{start: tr.tFault, end: tr.tFault.Add(time.Millisecond), ok: true, egress: 9})
			}
			for i := 0; i < 40; i++ {
				tag := byte(2)
				if tc == "churn" && i%2 == 1 && i < 29 {
					tag = 3
				}
				at := tr.tFault.Add(time.Duration(i+2) * time.Second)
				if tc == "late" && i == 30 {
					tr.j.add(opEvent{start: at.Add(-100 * time.Millisecond), end: at.Add(4900 * time.Millisecond), err: "timeout"})
					break
				}
				tr.j.add(opEvent{start: at.Add(-100 * time.Millisecond), end: at, ok: true, egress: tag})
			}
			r := tr.judgeRecovery()
			tr.judgeLanding(&r)
			if (tc == "steady") != (r.verdict == "pass") {
				t.Fatalf("unexpected verdict %+v", r)
			}
		})
	}
}

func TestJudgeOutageNeedsEvidence(t *testing.T) {
	r := runTrial(t, scenario{id: "O-noop", work: shortTCP, paths: pair(true), activate: noFault, outage: 10 * time.Second}, 1, io.Discard)
	if r.verdict != "harness_failure" {
		t.Fatalf("unrealized outage: %+v", r)
	}
}

func TestJudgeBlackhole(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := newSimPath(1, pair(true)[0], 1)
		p.set(func(p *simPath) { p.mode = faultBlackhole })
		c, err := p.ListenPacket(context.Background(), serviceAddr)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		if _, err := c.WriteTo(request('U', 1), serviceUDPAddr); err != nil {
			t.Fatal(err)
		}
		stream, err := p.DialContext(context.Background(), "tcp", serviceAddr)
		if err != nil {
			t.Fatal(err)
		}
		defer stream.Close()
		if _, err := stream.Write(request('S', 1)); err != nil {
			t.Fatal(err)
		}
		time.Sleep(10 * time.Millisecond)
		p.set(func(p *simPath) { p.mode = faultNone })
		time.Sleep(150 * time.Millisecond)
		synctest.Wait()
		if len(c.(*simPacketConn).in) != 0 {
			t.Error("discarded packet returned")
		}
		defer closeAt(stream, time.Now().Add(time.Second)).Stop()
		if n, _ := stream.Read(make([]byte, shortSize)); n > 0 {
			t.Error("discarded request returned")
		}
	})
}

func TestJudgeControlRate(t *testing.T) {
	tr := testTrial()
	for i := range 300 {
		at := tr.tFault.Add(time.Duration(i) * 3 * time.Second)
		tr.j.add(opEvent{start: at, end: at.Add(2900 * time.Millisecond), ok: true, egress: 1})
	}
	if tr.judgeControl(tr.tFault, tr.tFault.Add(15*time.Minute)).verdict == "pass" {
		t.Fatal("control accepted one third of planned throughput")
	}
}

func TestJudgeSwitchReason(t *testing.T) {
	tap := &switchTap{w: io.Discard}
	io.WriteString(tap, "level=INFO msg=\"tcp switch: L01 -> L02 (consecutive failures, no prior release)\" tag=auto")
	if got := tap.firstAfter(time.Time{}, shortTCP); !strings.HasPrefix(got, "consecutive failures") {
		t.Fatalf("got %q", got)
	}
}

func TestJudgeConfig(t *testing.T) {
	for _, tt := range [][2]string{{"bad", ""}, {"", "missing"}, {"", "L,missing"}, {"", "N,"}, {"heldout", "F01"}} {
		if _, err := selectScenarios(tt[0], tt[1]); err == nil {
			t.Errorf("accepted %q", tt)
		}
	}
	if _, err := parseSeeds("0-10000"); err == nil {
		t.Error("excessive range accepted")
	}
	if seeds, err := parseSeeds("18446744073709551615"); err != nil || len(seeds) != 1 || seeds[0] != math.MaxUint64 {
		t.Fatal(seeds, err)
	}
}

func TestJudgeReplay(t *testing.T) {
	var d deliveries
	d.record(1, 1)
	d.record(2, 2)
	if d.failure() != "" {
		t.Fatal(d.failure())
	}
	d.record(1, 2)
	if d.failure() == "" {
		t.Fatal("replay missed")
	}
}

func TestReplyIDIntegrity(t *testing.T) {
	for bit := range 64 {
		b := frame(datagramSize, 1, 2)
		id := uint64(1) ^ (uint64(1) << bit)
		binary.BigEndian.PutUint64(b, id)
		if _, ok := verify(b, id); ok {
			t.Errorf("accepted a reply with ID bit %d flipped", bit)
		}
	}
}

func TestJudgeSessionReply(t *testing.T) {
	reply := func(id uint64) simDatagram { return simDatagram{frame(datagramSize, id, 2), serviceUDPAddr} }
	changedID := func(from, to uint64) simDatagram {
		d := reply(from)
		binary.BigEndian.PutUint64(d.b, to)
		return d
	}
	corrupt := reply(2)
	corrupt.b[20]++
	corruptLate := reply(1)
	corruptLate.b[20]++
	for _, tc := range []struct {
		name    string
		replies []simDatagram
		want    string // error prefix; "" for the reply's egress
	}{
		{"reply", []simDatagram{reply(2)}, ""},
		{"late reply first", []simDatagram{reply(1), reply(2)}, ""},
		{"only a late reply", []simDatagram{reply(1)}, "read: caller deadline"},
		{"unissued ID first", []simDatagram{reply(3), reply(2)}, "integrity"},
		{"late ID changed to current", []simDatagram{changedID(1, 2)}, "integrity"},
		{"current ID changed to late", []simDatagram{changedID(2, 1), reply(2)}, "integrity"},
		{"ID zero", []simDatagram{reply(0)}, "integrity"},
		{"corrupt", []simDatagram{corrupt}, "integrity"},
		{"corrupt late reply", []simDatagram{corruptLate, reply(2)}, "integrity"},
		{"wrong source", []simDatagram{{reply(2).b, silentUDPAddr}, reply(2)}, "integrity"},
		{"short", []simDatagram{{reply(2).b[:50], serviceUDPAddr}}, "integrity"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				replies := make(chan simDatagram, len(tc.replies))
				for _, d := range tc.replies {
					replies <- d
				}
				egress, err := awaitReply(replies, nil, 2, time.Now().Add(udpTimeout))
				if tc.want == "" {
					if err != nil || egress != 2 {
						t.Fatalf("got egress %d, %v", egress, err)
					}
				} else if err == nil || !strings.HasPrefix(err.Error(), tc.want) {
					t.Fatalf("got %v, want %s", err, tc.want)
				}
			})
		})
	}
}

func TestJudgeExitMetrics(t *testing.T) {
	tr := testTrial()
	tr.faulted = nil
	tr.sc.exits = map[byte]byte{2: 1}
	tr.trialEnd = tr.tFault.Add(12 * time.Minute)
	tr.capturePaths(tr.tFault)
	for _, e := range []struct {
		minute int
		path   byte
	}{{1, 2}, {2, 3}, {4, 1}, {7, 3}} {
		at := tr.tFault.Add(time.Duration(e.minute) * time.Minute)
		tr.j.add(opEvent{start: at.Add(-time.Second), end: at, ok: true, egress: e.path})
	}
	m := tr.metrics(tr.j.snapshot())
	if m.MemberChanges != 4 || m.ExitChanges != 3 || m.Peak != 2 || m.Distinct != 2 || m.Returns != 2 || m.HealthyDepartures != 3 || m.MinimumMS != 120000 || m.BestMS != 240000 || m.ObservedMS != 720000 || math.Abs(m.WeightedUS-(7000+7*18000)/12.0) > 1e-6 {
		t.Fatalf("%+v", m)
	}
}

func TestJudgeLatencyChange(t *testing.T) {
	tr := testTrial()
	tr.faulted = nil
	tr.capturePaths(tr.tFault)
	tr.trialEnd = tr.tFault.Add(10 * time.Second)
	tr.paths[0].latency = 100 * time.Millisecond
	tr.capturePaths(tr.tFault.Add(4 * time.Second))
	m := tr.metrics(tr.j.snapshot())
	if m.BestMS != 4000 || m.WeightedUS != 46800 {
		t.Fatalf("%+v", m)
	}
}

func TestJudgeDrain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tr := testTrial()
		tr.tFault = time.Now()
		tr.trialEnd = time.Now().Add(time.Second)
		tr.j.issue(time.Now())
		go func() {
			time.Sleep(udpTimeout)
			tr.j.add(opEvent{start: tr.tFault, end: time.Now(), err: "deadline"})
		}()
		tr.observeEnd()
		events := tr.j.snapshot()
		if len(events) != 2 || !tr.failedDuring(events[1], tr.tFault, tr.trialEnd) {
			t.Fatal("pending exchange escaped the cutoff")
		}
	})
}

func TestJudgeRollingChurn(t *testing.T) {
	tr := testTrial()
	tr.sc = scenario{id: "noise", work: shortTCP, churnOnly: 10 * time.Minute, rollingLimit: 1}
	tr.faulted = nil
	tr.measured = true
	tr.trialEnd = tr.tFault.Add(tr.sc.churnOnly)
	for i := range 600 {
		at := tr.tFault.Add(time.Duration(i) * time.Second)
		path := byte(1)
		if i >= 10 && i < 30 {
			path = 2
		}
		tr.j.add(opEvent{start: at, end: at.Add(100 * time.Millisecond), ok: true, egress: path})
	}
	res := tr.finish(tr.judgeChurn(tr.tFault, tr.trialEnd), io.Discard)
	if res.verdict != "acceptance_failure" || res.metrics.Peak != 2 {
		t.Fatalf("burst accepted: %+v", res)
	}
}

func TestJudgeSharedExit(t *testing.T) {
	tr := testTrial()
	tr.sc.exits = map[byte]byte{2: 1}
	tr.capturePaths(tr.tFault)
	tr.j.add(opEvent{start: tr.tFault, end: tr.tFault.Add(time.Second), ok: true, egress: 2})
	m := tr.metrics(tr.j.snapshot())
	if m.MemberChanges != 1 || m.ExitChanges != 0 || m.Distinct != 1 {
		t.Fatalf("%+v", m)
	}
}
