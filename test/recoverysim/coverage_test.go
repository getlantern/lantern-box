package recoverysim

import (
	"context"
	"io"
	"testing"
	"testing/synctest"
	"time"

	"github.com/getlantern/lantern-box/adapter"
	"github.com/sagernet/sing/service"
	"github.com/sagernet/sing/service/pause"
)

type action uint8

const (
	none action = iota
	reverseLatency
	alternateLatency
	networkChange
	suspend
	replaceMember
)

func sameProtocolFault(fault func(*simPath)) activation {
	return func(_ workload, inc *simPath, others []*simPath) []*simPath {
		var broken []*simPath
		for _, p := range append([]*simPath{inc}, others...) {
			if p.Type() == inc.Type() {
				p.set(fault)
				broken = append(broken, p)
			}
		}
		return broken
	}
}

func alsoDifferentProtocol(fault activation) activation {
	return func(w workload, inc *simPath, others []*simPath) []*simPath {
		broken := fault(w, inc, others)
		for _, p := range others {
			if p.Type() != inc.Type() {
				return append(broken, fault(w, p, nil)...)
			}
		}
		return broken
	}
}

func closeServiceAll(_ workload, inc *simPath, others []*simPath) []*simPath {
	return setEvery(inc, others, func(p *simPath) { p.closeService = true })
}

func additionalScenarios() []scenario {
	mixed := map[string]string{"P5": "hysteria2", "P6": "trojan"}
	near := pool()
	near[4].latency = 36 * time.Millisecond
	near[5].latency = 45 * time.Millisecond
	farther := pool()
	farther[4].latency = 55 * time.Millisecond
	block := sameProtocolFault(func(p *simPath) { p.mode = faultBlackhole })
	freeze := sameProtocolFault(func(p *simPath) { p.freezeAfter = 16 << 10 })
	throttle := faultIncumbent(func(p *simPath) { p.throttleAfter = 16 << 10; p.throttleInterval = time.Second })
	limitAll := func(interval time.Duration) activation {
		return faultEvery(func(p *simPath) { p.throttleAfter = 16 << 10; p.throttleInterval = interval })
	}
	small := func() []pathSpec { return incidentPool()[:3] }
	sparsePoll := func(id string, interval time.Duration, blocked int) scenario {
		const duration = 10 * time.Minute
		return scenario{
			id: id, work: shortTCP, paths: pool(), probes: probesUp,
			fixedCadence: true, pacing: interval, churnOnly: duration,
			// Two consecutive misses can trigger failover when probes still pass.
			minSuccesses: int(duration/interval) - 2*blocked,
			activate: func(w workload, inc *simPath, others []*simPath) []*simPath {
				return setAll(faultAppBlackhole)(w, inc, others[:blocked-1])
			},
		}
	}
	return []scenario{
		sparsePoll("K40-poll.40s-two-blocked", 40*time.Second, 2),
		sparsePoll("K41-poll.60s-two-blocked", time.Minute, 2),
		sparsePoll("K42-poll.40s-three-blocked", 40*time.Second, 3),
		sparsePoll("K43-poll.60s-three-blocked", time.Minute, 3),
		{id: "K01-poll.linger3s", work: shortTCP, paths: pool(), activate: noFault, control: 10 * time.Minute, strict: true, requestKind: 'K', pacing: 10 * time.Second, linger: 3 * time.Second},
		{id: "K02-poll.linger5s", work: shortTCP, paths: pool(), activate: noFault, control: 10 * time.Minute, strict: true, requestKind: 'K', pacing: 10 * time.Second, linger: 5 * time.Second},
		{id: "K03-poll.nolinger", work: shortTCP, paths: pool(), activate: noFault, control: 10 * time.Minute, strict: true, requestKind: 'K', pacing: 10 * time.Second},
		{id: "K04-poll.rapid", work: shortTCP, paths: pool(), activate: noFault, control: 10 * time.Minute, strict: true, requestKind: 'K', pacing: 6 * time.Second, linger: 5 * time.Second},
		{id: "K10-freeze.aborts-none", work: persistentTCP, paths: pair(true), activate: freezeInc(16 << 10)},
		{id: "K11-freeze.aborts-1s", work: persistentTCP, paths: pair(true), activate: freezeInc(16 << 10), cancelInterval: time.Second},
		{id: "K12-freeze.aborts-200ms", work: persistentTCP, paths: pair(true), activate: freezeInc(16 << 10), cancelInterval: 200 * time.Millisecond},
		{id: "K20-plaintext.long-poll", work: shortTCP, paths: pool(), activate: noFault, control: 10 * time.Minute, strict: true, requestKind: 'L', pacing: longPollWait, clientTimeout: time.Minute},
		{id: "K21-plaintext.isolated-post", work: shortTCP, paths: pair(true), activate: noFault, control: time.Minute, strict: true, requestKind: 'H', clientTimeout: patientTimeout, minSuccesses: 45},
		{id: "K30-plaintext.upload", work: shortTCP, paths: pool(), activate: noFault, control: 10 * time.Minute, strict: true, requestKind: 'U', pacing: uploadChunks * uploadInterval, clientTimeout: time.Minute, warmup: 105 * time.Second},
		{id: "V01-persistent.single-freeze", work: persistentTCP, paths: near, protocols: mixed, activate: freezeInc(16 << 10), requireBest: true},
		{id: "V02-short.single-silent", work: shortTCP, paths: near, protocols: mixed, activate: appBlackholeInc, probes: probesUp, requireBest: true},
		{id: "V03-short.silent-alternate", work: shortTCP, paths: near, protocols: mixed, activate: alsoDifferentProtocol(appBlackholeInc), probes: probesUp, requireBest: true},
		{id: "V04-persistent.far-freeze", work: persistentTCP, paths: farther, protocols: mixed, activate: freeze, probes: probesUp},
		{id: "V05-short.far-silent", work: shortTCP, paths: farther, protocols: mixed, activate: sameProtocolFault(func(p *simPath) { p.mode = faultAppBlackhole }), probes: probesUp},
		{id: "V06-udp.silent", work: shortUDP, paths: near, protocols: mixed, activate: sameProtocolFault(func(p *simPath) { p.mode = faultUDPReplyDrop }), probes: probesUp, requireBest: true},
		{id: "V07-persistent.frozen-alternate", work: persistentTCP, paths: near, protocols: mixed, activate: alsoDifferentProtocol(freezeInc(16 << 10)), probes: probesUp, requireBest: true},
		{requireBest: true, id: "D01-short.protocol-block", work: shortTCP, paths: near, protocols: mixed, activate: block, order: orderShuffled},
		{requireBest: true, id: "D02-persistent.protocol-freeze", work: persistentTCP, paths: near, protocols: mixed, activate: freeze, probes: probesUp, order: orderShuffled},
		{requireBest: true, id: "D03-short.single-server", work: shortTCP, paths: near, protocols: mixed, activate: blackholeInc, order: orderShuffled},
		{requireBest: true, id: "D04-persistent.slow-alternate", work: persistentTCP, paths: pool(), protocols: mixed, activate: freezeInc(16 << 10)},
		{requireBest: true, id: "D05-persistent.bad-alternate", work: persistentTCP, paths: near, protocols: mixed, activate: func(_ workload, inc *simPath, others []*simPath) []*simPath {
			inc.set(func(p *simPath) { p.freezeAfter = 16 << 10 })
			others[3].set(func(p *simPath) { p.mode = faultBlackhole })
			return []*simPath{inc, others[3]}
		}},
		{requireBest: true, id: "D06-short.cross-protocol", work: shortTCP, paths: near, protocols: map[string]string{"P2": "trojan", "P4": "hysteria2", "P6": "trojan"}, activate: correlatedBlackhole},
		{id: "D07-short.healthy", work: shortTCP, paths: near, protocols: mixed, activate: noFault, control: controlDuration, strict: true, order: orderShuffled},
		{requireBest: true, id: "D08-udp.protocol-block", work: shortUDP, paths: near, protocols: mixed, activate: block},
		{requireBest: true, id: "D09-short.protocol-silent", work: shortTCP, paths: near, protocols: mixed, activate: sameProtocolFault(func(p *simPath) { p.mode = faultAppBlackhole }), probes: probesUp},
		{id: "D10-persistent.compound", work: persistentTCP, paths: farther, protocols: mixed, activate: func(w workload, inc *simPath, others []*simPath) []*simPath {
			broken := freeze(w, inc, others)
			others[0].set(func(p *simPath) { p.mode = faultBlackhole })
			return broken
		}},
		{id: "F11-short.deadline-probes-up", work: shortTCP, paths: small(), activate: appBlackholeInc, probes: probesUp, clientTimeout: 500 * time.Millisecond},
		{id: "F12-short.deadline-probes-lost", work: shortTCP, paths: small(), activate: func(w workload, inc *simPath, others []*simPath) []*simPath {
			time.AfterFunc(2*time.Second, func() { inc.set(func(p *simPath) { p.mode = faultBlackhole }) })
			return appBlackholeInc(w, inc, others)
		}, clientTimeout: 500 * time.Millisecond},
		{id: "F13-short.site-recovers-first", work: shortTCP, paths: small(), activate: closeServiceAll, probes: probesUp, churnOnly: 5 * time.Minute, churnRestore: 1, minSuccesses: 200},
		{id: "F14-short.site-recovers-last", work: shortTCP, paths: small(), activate: closeServiceAll, probes: probesUp, churnOnly: 5 * time.Minute, churnRestore: 3, minSuccesses: 200},
		{id: "X03-persistent.freeze-16k", work: persistentTCP, paths: pair(true), activate: freezeInc(16 << 10)},
		{id: "X04-persistent.freeze-25-segments", work: persistentTCP, paths: pair(true), activate: faultIncumbent(func(p *simPath) { p.freezeSegments = 25 })},
		{id: "X05-persistent.throttle", work: persistentTCP, paths: pair(true), throughputRecovery: true, activate: throttle},
		{id: "X06-persistent.throttle-retry", work: persistentTCP, paths: pair(true), throughputRecovery: true, retrySlow: true, activate: throttle},
		{id: "C06-persistent.slow-progress", work: persistentTCP, paths: pair(true), throughputRecovery: true, control: controlDuration, strict: true, activate: func(_ workload, inc *simPath, _ []*simPath) []*simPath {
			inc.set(func(p *simPath) { p.throttleAfter = 16 << 10; p.throttleInterval = slowChunkInterval })
			return nil
		}},
		{id: "C07-persistent.capped-retry", work: persistentTCP, paths: pair(true), retrySlow: true, churnOnly: 10 * time.Minute, strict: true, activate: limitAll(time.Second)},
		{id: "C08-persistent.shared-cap", work: persistentTCP, paths: pair(true), progressTimeout: 2500 * time.Millisecond, churnOnly: 10 * time.Minute, strict: true, activate: limitAll(3 * time.Second)},
		{id: "C09-persistent.equal-throttle", work: persistentTCP, paths: pair(true), throughputRecovery: true, retrySlow: true, churnOnly: controlDuration, keepIncumbent: true, activate: limitAll(time.Second)},
		{id: "F01-short.fixed-primary", work: shortTCP, paths: incidentPool(), activate: blackholeInc, fixed: 1, jitter: true, warmup: longWarmup, order: orderShuffled},
		{id: "F02-short.fixed-alternate", work: shortTCP, paths: small(), activate: blackholeInc, fixed: 2},
		{id: "F03-short.shared-exit", work: shortTCP, paths: small(), activate: blackholeInc, exits: map[byte]byte{2: 1}, strict: true},
		{id: "F04-short.deadline", work: shortTCP, paths: small(), activate: blackholeInc, clientTimeout: 500 * time.Millisecond},
		{id: "F05-tcp-udp", work: shortTCP, paths: small(), activate: blackholeInc, mixed: true},
		{id: "F06-short.network-change", work: shortTCP, paths: small(), activate: blackholeInc, action: networkChange},
		{id: "F07-short.pause", work: shortTCP, paths: small(), activate: blackholeInc, action: suspend},
		{id: "F08-short.rejoin", work: shortTCP, paths: small(), activate: blackholeInc, action: replaceMember},
		{id: "F09-short.restored-best", work: shortTCP, paths: small(), activate: blackholeInc, restoreAfter: stabilityWindow},
		{id: "F10-short.deadline-during-recovery", work: shortTCP, paths: small(), activate: blackholeInc, retryTimeout: 500 * time.Millisecond},
		{id: "N07-short.reversal", work: shortTCP, paths: small(), activate: noFault, control: 15 * time.Minute, action: reverseLatency, warmup: longWarmup},
		{id: "N08-short.alternating", work: shortTCP, paths: pair(true), activate: noFault, control: 15 * time.Minute, action: alternateLatency, strict: true},
		{id: "N09-short.equal", work: shortTCP, paths: pair(true), activate: noFault, control: 15 * time.Minute, jitter: true, strict: true},
		{id: "N10-short.long", work: shortTCP, paths: small(), activate: noFault, control: 2 * time.Hour, jitter: true, strict: true, heldOut: true},
		{id: "N11-short.flaky-fast", work: shortTCP, paths: small(), activate: func(_ workload, p *simPath, _ []*simPath) []*simPath {
			p.set(func(p *simPath) { p.flaky = .05 })
			return nil
		}, churnOnly: 10 * time.Minute},
	}
}

type mutableGroup interface {
	adapter.MutableOutboundGroup
	InterfaceUpdated(context.Context)
}

func (tr *trial) exercise(t *testing.T, ctx context.Context, g mutableGroup) {
	switch tr.sc.action {
	case none:
		return
	case reverseLatency:
		tr.incumbent.set(func(p *simPath) { p.latency = 100 * time.Millisecond })
		tr.capturePaths(time.Now())
	case alternateLatency:
		for i := 0; i < 5; i++ {
			if i > 0 {
				sleepUntil(tr.tFault.Add(time.Duration(i) * 3 * time.Minute))
			}
			for idx, p := range tr.paths {
				p.set(func(p *simPath) { p.latency = time.Duration(20+15*((idx+i)%2)) * time.Millisecond })
			}
			tr.capturePaths(time.Now())
		}
	default:
		var alt *simPath
		for _, p := range tr.paths {
			if p != tr.incumbent {
				alt = p
				break
			}
		}
		started := make(chan struct{})
		alt.set(func(p *simPath) { p.watch = started })
		select {
		case <-started:
		case <-time.After(recoveryBudget):
			tr.fixtureFailed("no alternate probe observed during replacement")
			return
		}
		switch tr.sc.action {
		case networkChange:
			g.InterfaceUpdated(ctx)
		case suspend:
			pm := service.FromContext[pause.Manager](ctx)
			pm.NetworkPause()
			time.Sleep(300 * time.Millisecond)
			pm.NetworkWake()
		case replaceMember:
			n, err := g.Remove(alt.Tag())
			if err != nil || n != 1 {
				t.Fatalf("remove %s: %d, %v", alt.Tag(), n, err)
			}
			n, err = g.Add(alt.Tag())
			if err != nil || n != 1 {
				t.Fatalf("re-add %s: %d, %v", alt.Tag(), n, err)
			}
		}
		synctest.Wait()
	}
}

func TestTransferProfiles(t *testing.T) {
	for _, sc := range additionalScenarios() {
		var cutoff int
		var interval time.Duration
		switch sc.id {
		case "X03-persistent.freeze-16k":
			cutoff = 16 << 10
		case "X04-persistent.freeze-25-segments":
			cutoff = 25 << 10
		case "X05-persistent.throttle", "X06-persistent.throttle-retry", "C07-persistent.capped-retry", "C09-persistent.equal-throttle":
			cutoff, interval = 16<<10, time.Second
		case "C08-persistent.shared-cap":
			cutoff, interval = 16<<10, 3*time.Second
		case "C06-persistent.slow-progress":
			cutoff, interval = 16<<10, slowChunkInterval
		default:
			continue
		}
		t.Run(sc.id, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := newSimPath(1, sc.paths[0], 1)
				sc.activate(sc.work, p, nil)
				for range 2 {
					conn, err := p.DialContext(t.Context(), "tcp", serviceAddr)
					if err != nil {
						t.Fatal(err)
					}
					defer conn.Close()
					if _, err := conn.Write(request('P', 0)); err != nil {
						t.Fatal(err)
					}
					if _, err := io.ReadFull(conn, make([]byte, cutoff)); err != nil {
						t.Fatal(err)
					}
					start := time.Now()
					if err := conn.SetReadDeadline(start.Add(interval + 2*time.Second)); err != nil {
						t.Fatal(err)
					}
					n, err := conn.Read(make([]byte, 1))
					if interval == 0 {
						if n != 0 || err == nil || time.Since(start) != 2*time.Second {
							t.Fatalf("expected silence after %d bytes, got %d bytes and %v after %s", cutoff, n, err, time.Since(start))
						}
					} else if n != 1 || err != nil || time.Since(start) != interval {
						t.Fatalf("expected progress after %s, got %d bytes and %v after %s", interval, n, err, time.Since(start))
					}
					conn.Close()
				}
			})
		})
	}
}
