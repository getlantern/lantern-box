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
}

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
			fmt.Fprintf(l.report, "%s%v\n", ArrivalsErrorPrefix, err)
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

func (a *arrivalConn) ReadFrom(b []byte) (int, net.Addr, error) {
	for {
		n, from, err := a.PacketConn.ReadFrom(b)
		if err != nil {
			return n, from, err
		}
		a.log.record(b[:n], from, a.port)
		if !isProbe(b[:n]) {
			return n, from, nil
		}
	}
}
