package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Stages a run reaches, in order: glamour-loop's names, which circumvolve
// scores (ladder.STAGES). Args, compile, listen and dial fail on the
// harness or the host before the spec's traffic, so they say nothing of the
// spec; handshake and transfer are the spec's. Compile also covers a spec
// the hysteria2x outbound refuses. glamour-eval's server is a stock
// hysteria2 inbound, so no run fails at serve until the normalizer lands.
const (
	StageArgs      = "args"
	StageCompile   = "compile"
	StageListen    = "listen"
	StageServe     = "serve"
	StageDial      = "dial"
	StageHandshake = "handshake"
	StageTransfer  = "transfer"
	StageLate      = "late"
	StageDone      = "done"
)

// LateBytes is the size of the late exchange: enough for a round trip,
// small beside the transfer.
const LateBytes = 1024

// Late is the late exchange a run makes after its transfer: after After,
// one exchange of LateBytes that must complete within Timeout. A zero After
// makes none.
type Late struct {
	After   time.Duration
	Timeout time.Duration
}

// Closed says why a run's connection closed under it. It is what the client
// saw, not whose doing it was: a server that died is as silent as a censor's
// drop, so a caller blaming the censor must know the server outlived the run.
const (
	// ClosedIdle: nothing arrived for the idle timeout, as when a censor
	// drops the flow's packets.
	ClosedIdle = "idle"
	// ClosedReset: the server had no such connection any more. It forgets one
	// that idled out at its end, as behind a block of the client's packets
	// that then lifts. Never sent under an obfs: the inbound then turns
	// resets off, and the same case idles out, or fails still open.
	ClosedReset = "reset"
	// ClosedUnreachable: the socket was told the server can't be reached. An
	// ICMP error says so when the server's port is closed, and when a
	// middlebox rejects the flow or forges one; so does a lost route here.
	ClosedUnreachable = "unreachable"
	// ClosedPeer: the server closed it.
	ClosedPeer = "peer"
	// ClosedLocal: this end did, for an error of its own or its socket's.
	ClosedLocal = "local"
)

// Result is one run's outcome, field for field glamour-loop's, and Closed
// and ClosedError, which glamour-loop doesn't have: set only when the run's
// connection closed during the transfer or before the late exchange was
// done, and absent when the run failed with it still open. Stage is the
// last stage reached: done when the transfer, and the late exchange if the
// run makes one, came back byte for byte. WireOut and WireIn count the UDP
// payload bytes the client's socket accepted and received, beneath the
// spec, the outbound's obfs and QUIC, so framing, injected and duplicated
// datagrams count. Attempted and MaxDatagram count every datagram the
// client tried to send, refused writes included, and the largest one's
// payload size. LocalAddr and ServerAddr name the run's flow.
type Result struct {
	Stage       string `json:"stage"`
	BytesSent   int    `json:"bytes_sent"`
	BytesEchoed int    `json:"bytes_echoed"`
	ByteExact   bool   `json:"byte_exact"`
	LateBytes   int    `json:"late_bytes,omitempty"`
	WireOut     int64  `json:"wire_bytes_out"`
	WireIn      int64  `json:"wire_bytes_in"`
	WireBytes   int64  `json:"wire_bytes"`
	Datagrams   int64  `json:"datagrams"`
	Attempted   int64  `json:"datagrams_attempted"`
	MaxDatagram int64  `json:"max_datagram"`
	LocalAddr   string `json:"local_addr,omitempty"`
	ServerAddr  string `json:"server_addr,omitempty"`
	ElapsedMS   int64  `json:"elapsed_ms"`
	Error       string `json:"error,omitempty"`
	Closed      string `json:"closed,omitempty"`
	ClosedError string `json:"closed_error,omitempty"`
	Trace       []Sent `json:"trace,omitempty"`
}

// Sent is one datagram the client tried to send, in a traced run: its
// number in the run, when it was admitted (milliseconds since the run's
// first datagram), its digest, its size, whether it was a probe, and
// whether the socket accepted it.
type Sent struct {
	N     int     `json:"n"`
	TMS   float64 `json:"t_ms"`
	ID    string  `json:"id"`
	Len   int     `json:"len"`
	Probe bool    `json:"probe,omitempty"`
	OK    bool    `json:"ok"`
}

// Trace asks for a traced run, with probes or without.
type Trace struct {
	On    bool
	Probe bool
}

// probeMagic starts every probe datagram, followed by the run's 8-byte
// nonce and the probe's 4-byte number, as glamour-loop's do. No QUIC
// packet starts with it: its first byte has the long-header bit clear and
// the fixed bit set, as a short-header packet does, but no connection uses
// the ID that follows.
var probeMagic = []byte("QGPROBE1")

func isProbe(b []byte) bool { return bytes.HasPrefix(b, probeMagic) }

// datagramID names a datagram by the first 8 bytes of its SHA-256, in hex.
// A QUIC datagram can't carry a number in its payload without breaking it,
// so its digest stands for the number: encryption under fresh keys makes
// every one distinct.
func datagramID(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:8])
}

// readyLine is what the server prints once every port listens; clients
// start only after it.
func readyLine(addrs []string) string { return "ready " + strings.Join(addrs, ",") }

// parsePorts reads a comma-separated list of distinct ports; empty is none.
func parsePorts(s string) ([]int, error) {
	if s == "" {
		return nil, nil
	}
	seen := map[int]bool{}
	var out []int
	for _, f := range strings.Split(s, ",") {
		p, err := strconv.Atoi(strings.TrimSpace(f))
		if err != nil || p < 1 || p > 65535 {
			return nil, fmt.Errorf("bad port %q in --ports", f)
		}
		if seen[p] {
			return nil, fmt.Errorf("port %d twice in --ports: every run gets its own", p)
		}
		seen[p] = true
		out = append(out, p)
	}
	return out, nil
}

// MinBytes and MaxBytes bound a transfer: §17.7's random 50–100 KB.
const (
	MinBytes = 50_000
	MaxBytes = 100_000
)

// checkTimeouts refuses a run timeout, or a late exchange's, that would
// fail every run at once: a failure the coordinator would read as the
// censor's.
func checkTimeouts(timeout time.Duration, late Late) error {
	switch {
	case timeout <= 0:
		return fmt.Errorf("--timeout must be above 0, not %v", timeout)
	case late.After < 0:
		return fmt.Errorf("--late-after must not be negative, not %v", late.After)
	case late.After > 0 && late.Timeout <= 0:
		return fmt.Errorf("--late-timeout must be above 0 with --late-after, not %v", late.Timeout)
	}
	return nil
}

func checkBytes(n int) error {
	if n < MinBytes || n > MaxBytes {
		return fmt.Errorf("a transfer is %d to %d bytes (§17.7), not %d", MinBytes, MaxBytes, n)
	}
	return nil
}
