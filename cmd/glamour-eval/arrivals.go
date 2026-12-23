package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"sync"
	"time"
)

// ArrivalLog records every datagram a server receives, one JSON line each,
// for the coordinator's onset measurement (glamour DESIGN §19.4), in
// glamour-loop's format. A lost line would read as a lost datagram, so the
// first failed or short write is kept (Err) and reported on report as an
// ArrivalsErrorPrefix line, which voids the batch.
type ArrivalLog struct {
	mu     sync.Mutex
	w      io.Writer
	report io.Writer
	err    error
	// lost gets the error when the report itself can't be written: the
	// coordinator would never learn the batch is void, so the server must
	// stop instead.
	lost chan error
}

// newArrivalLog logs to w and reports a failure on report.
func newArrivalLog(w, report io.Writer) *ArrivalLog {
	return &ArrivalLog{w: w, report: report, lost: make(chan error, 1)}
}

// Lost receives the error if the log's failure couldn't be reported.
func (l *ArrivalLog) Lost() <-chan error { return l.lost }

// ArrivalsErrorPrefix starts the line a server prints when its arrival log
// fails (circumvolve's coordinator.ARRIVALS_ERROR).
const ArrivalsErrorPrefix = "arrivals-error "

// Err is the log's first write failure, or nil.
func (l *ArrivalLog) Err() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.err
}

// Arrival is one line of the log.
type Arrival struct {
	ID    string `json:"arrival"`
	Len   int    `json:"len"`
	Port  int    `json:"port"`
	From  string `json:"from"`
	Probe bool   `json:"probe,omitempty"`
	TMS   int64  `json:"t_unix_ms"`
}

func (l *ArrivalLog) record(b []byte, from net.Addr, port int) {
	line, _ := json.Marshal(Arrival{ID: datagramID(b), Len: len(b), Port: port, From: from.String(),
		Probe: isProbe(b), TMS: time.Now().UnixMilli()})
	line = append(line, '\n')
	l.mu.Lock()
	defer l.mu.Unlock()
	n, err := l.w.Write(line)
	if err == nil && n < len(line) {
		err = io.ErrShortWrite
	}
	if err != nil && l.err == nil {
		l.err = err
		if l.report != nil {
			line := fmt.Sprintf("%s%v\n", ArrivalsErrorPrefix, err)
			n, rerr := io.WriteString(l.report, line)
			if rerr == nil && n < len(line) {
				rerr = io.ErrShortWrite
			}
			if rerr != nil && l.lost != nil {
				select {
				case l.lost <- fmt.Errorf("reporting the arrival log's failure (%v): %w", err, rerr):
				default:
				}
			}
		}
	}
}

// Wrap logs every datagram read from pc, and keeps the probes from the
// reader.
func (l *ArrivalLog) Wrap(pc net.PacketConn) net.PacketConn {
	port := 0
	if a, ok := pc.LocalAddr().(*net.UDPAddr); ok {
		port = a.Port
	}
	return &arrivalConn{PacketConn: pc, log: l, port: port}
}

type arrivalConn struct {
	net.PacketConn
	log  *ArrivalLog
	port int
}

// maxDatagram holds any UDP payload. The reader's buffer may be smaller:
// quic-go reads into 1452 bytes, and a spec may inject up to 2048, so the
// log reads each datagram whole, digests all of it, and then hands the
// reader what fits, truncated as a short read from a socket is.
const maxDatagram = 64 << 10

var arrivalBufs = sync.Pool{New: func() any { return new([maxDatagram]byte) }}

func (a *arrivalConn) ReadFrom(b []byte) (int, net.Addr, error) {
	buf := arrivalBufs.Get().(*[maxDatagram]byte)
	defer arrivalBufs.Put(buf)
	for {
		n, from, err := a.PacketConn.ReadFrom(buf[:])
		if err != nil {
			return copy(b, buf[:n]), from, err
		}
		a.log.record(buf[:n], from, a.port)
		if !isProbe(buf[:n]) {
			return copy(b, buf[:n]), from, nil
		}
	}
}
