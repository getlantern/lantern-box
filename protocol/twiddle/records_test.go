package twiddle

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/log"
	M "github.com/sagernet/sing/common/metadata"
	N "github.com/sagernet/sing/common/network"
	"github.com/stretchr/testify/require"

	"github.com/getlantern/lantern-box/option"
)

// The record report compares the TLS records yamux and tmux put on the wire,
// for each protocol type: the first records of a tunnel, which twiddle2's
// start shaping draws from a model of real TLS, and the distribution of
// record sizes in bulk transfers each way.
//
//	TWIDDLE_RECORDS=1 go test ./protocol/twiddle -run TestRecordReport -v
const envRecords = "TWIDDLE_RECORDS"

// wireRecord is one TLS record on the wire: its type and length with
// header, signed positive from the client.
type wireRecord struct {
	typ byte
	n   int
}

type recordLog struct {
	mu   sync.Mutex
	recs []wireRecord
}

func (l *recordLog) add(b []byte, fromClient bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for p := b; len(p) >= 5; {
		n := 5 + int(binary.BigEndian.Uint16(p[3:5]))
		r := wireRecord{typ: p[0], n: n}
		if !fromClient {
			r.n = -n
		}
		l.recs = append(l.recs, r)
		if n > len(p) {
			break
		}
		p = p[n:]
	}
}

func (l *recordLog) take() []wireRecord {
	l.mu.Lock()
	defer l.mu.Unlock()
	r := l.recs
	l.recs = nil
	return r
}

// recordingConn logs the records written through it. twiddle writes whole
// records, so each write parses from its start.
type recordingConn struct {
	net.Conn
	log    *recordLog
	client bool
}

func (c *recordingConn) Write(b []byte) (int, error) {
	c.log.add(b, c.client)
	return c.Conn.Write(b)
}

type recordingDialer struct {
	N.Dialer
	log *recordLog
}

func (d recordingDialer) DialContext(ctx context.Context, network string, dest M.Socksaddr) (net.Conn, error) {
	c, err := d.Dialer.DialContext(ctx, network, dest)
	if err != nil {
		return nil, err
	}
	return &recordingConn{Conn: c, log: d.log, client: true}, nil
}

// bulkRouter echoes on port 80, sends bulkBytes and closes on port 1, and
// drains on port 2.
type bulkRouter struct{ tmRouter }

const bulkBytes = 4 << 20

func (r *bulkRouter) RouteConnectionEx(ctx context.Context, conn net.Conn, md adapter.InboundContext, onClose N.CloseHandlerFunc) {
	switch md.Destination.Port {
	case 1:
		go func() {
			_, _ = conn.Write(make([]byte, bulkBytes))
			_ = conn.Close()
		}()
	case 2:
		go func() {
			n, _ := io.Copy(io.Discard, conn)
			_, _ = fmt.Fprint(conn, n)
			_ = conn.Close()
		}()
	default:
		r.tmRouter.RouteConnectionEx(ctx, conn, md, onClose)
	}
}

func (r *bulkRouter) RouteConnection(ctx context.Context, conn net.Conn, md adapter.InboundContext) error {
	r.RouteConnectionEx(ctx, conn, md, nil)
	return nil
}

func TestRecordReport(t *testing.T) {
	if os.Getenv(envRecords) != "1" {
		t.Skip("set " + envRecords + "=1 for the record report")
	}
	for _, v := range versions {
		for _, mux := range []string{"yamux", "tmux"} {
			t.Run(v.name+"/"+mux, func(t *testing.T) { recordReport(t, v.inbound, v.outbound, mux) })
		}
	}
}

func recordReport(t *testing.T, newInbound inboundFunc, newOutbound func(context.Context, adapter.Router, log.ContextLogger, string, option.TwiddleOutboundOptions) (adapter.Outbound, error), mux string) {
	rl := &recordLog{}
	key, _, _ := creds(t)
	ib := newTestInbound(t, newInbound, &bulkRouter{}, false, key)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go ib.NewConnection(context.Background(), &recordingConn{Conn: c, log: rl}, adapter.InboundContext{}, func(error) {})
		}
	}()
	e := &egress{ln: ln, key: key}
	e.ib.Store(ib)
	ob := e.client(t, newOutbound, mux)
	ob.dialer = recordingDialer{Dialer: ob.dialer, log: rl}

	// A browsing-like start: a request on one stream and its reply, a DNS
	// lookup, a second stream.
	dial := func(port uint16) net.Conn {
		c, err := ob.DialContext(context.Background(), N.NetworkTCP, M.ParseSocksaddrHostPort("192.0.2.1", port))
		require.NoError(t, err)
		require.NoError(t, c.SetDeadline(time.Now().Add(30*time.Second)))
		return c
	}
	c := dial(80)
	_, err = c.Write(make([]byte, 517))
	require.NoError(t, err)
	_, err = io.ReadFull(c, make([]byte, 517))
	require.NoError(t, err)
	u, err := ob.DialContext(context.Background(), N.NetworkUDP, M.ParseSocksaddr("192.0.2.1:53"))
	require.NoError(t, err)
	_, err = u.Write(make([]byte, 40))
	require.NoError(t, err)
	_ = u.SetReadDeadline(time.Now().Add(10 * time.Second))
	_, err = u.Read(make([]byte, 100))
	require.NoError(t, err)
	c2 := dial(80)
	_, err = c2.Write(make([]byte, 300))
	require.NoError(t, err)
	_, err = io.ReadFull(c2, make([]byte, 300))
	require.NoError(t, err)
	time.Sleep(200 * time.Millisecond)
	start := rl.take()

	// Bulk each way.
	d := dial(1)
	n, err := io.Copy(io.Discard, d)
	require.NoError(t, err)
	require.Equal(t, int64(bulkBytes), n)
	time.Sleep(100 * time.Millisecond)
	down := rl.take()
	up := dial(2)
	_, err = up.Write(make([]byte, bulkBytes))
	require.NoError(t, err)
	time.Sleep(300 * time.Millisecond)
	upRecs := rl.take()
	for _, x := range []net.Conn{c, c2, u, d, up} {
		_ = x.Close()
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "start (%d records, +client -egress, h=handshake):", len(start))
	for i, r := range start {
		if i == 50 {
			sb.WriteString(" ...")
			break
		}
		tag := ""
		if r.typ == 0x16 {
			tag = "h"
		}
		fmt.Fprintf(&sb, " %+d%s", r.n, tag)
	}
	t.Log(sb.String())
	t.Log("bulk download, egress records: " + histogram(down, false))
	t.Log("bulk download, client records: " + histogram(down, true))
	t.Log("bulk upload, client records:   " + histogram(upRecs, true))
	t.Log("bulk upload, egress records:   " + histogram(upRecs, false))
}

// histogram summarises one direction's records: count, bytes per record and
// the most common lengths.
func histogram(recs []wireRecord, client bool) string {
	counts := map[int]int{}
	total, bytes := 0, 0
	for _, r := range recs {
		if (r.n > 0) != client {
			continue
		}
		n := r.n
		if n < 0 {
			n = -n
		}
		counts[n]++
		total++
		bytes += n
	}
	type kv struct{ n, c int }
	var top []kv
	for n, c := range counts {
		top = append(top, kv{n, c})
	}
	slices.SortFunc(top, func(a, b kv) int {
		if a.c != b.c {
			return b.c - a.c
		}
		return a.n - b.n
	})
	var sb strings.Builder
	fmt.Fprintf(&sb, "%d records, %.0f B/record; top lengths:", total, float64(bytes)/float64(max(1, total)))
	for i := 0; i < len(top) && i < 8; i++ {
		fmt.Fprintf(&sb, " %d:%.1f%%", top[i].n, 100*float64(top[i].c)/float64(max(1, total)))
	}
	return sb.String()
}
