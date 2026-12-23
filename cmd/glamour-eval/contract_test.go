package main

import (
	"bufio"
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"io/fs"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// The golden files are glamour-loop's own output, from circumvolve's
// harness at 55a9739 (censorship-scenarios/QUIC-Glamour/harness): a traced
// and probed run that was done (its trace cut to four entries, one a
// probe), a run refused at the handshake, a spec that didn't compile, and
// the server's arrival lines for a datagram and a probe. glamour-eval must
// read and write them byte for byte, so circumvolve's parsing holds.
func TestResultsMatchGlamourLoop(t *testing.T) {
	for _, line := range goldenLines(t, "glamour-loop-results.jsonl") {
		var r Result
		dec := json.NewDecoder(strings.NewReader(line))
		dec.DisallowUnknownFields()
		require.NoError(t, dec.Decode(&r), line)
		got, err := json.Marshal(r)
		require.NoError(t, err)
		require.Equal(t, line, string(got))
	}
}

func TestArrivalsMatchGlamourLoop(t *testing.T) {
	for _, line := range goldenLines(t, "glamour-loop-arrivals.jsonl") {
		var a Arrival
		dec := json.NewDecoder(strings.NewReader(line))
		dec.DisallowUnknownFields()
		require.NoError(t, dec.Decode(&a), line)
		got, err := json.Marshal(a)
		require.NoError(t, err)
		require.Equal(t, line, string(got))
	}
}

// A full Result has exactly glamour-loop's keys and the two that say why a
// connection closed, so no field was added or renamed that the golden
// lines, which omit the empty ones, wouldn't show.
func TestResultKeys(t *testing.T) {
	full := Result{Stage: StageLate, LateBytes: 1, LocalAddr: "a", ServerAddr: "b", Error: "e", Closed: ClosedIdle,
		ClosedError: "c", Trace: []Sent{{Probe: true}}}
	b, err := json.Marshal(full)
	require.NoError(t, err)
	var m map[string]any
	require.NoError(t, json.Unmarshal(b, &m))
	var keys []string
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	require.Equal(t, []string{"byte_exact", "bytes_echoed", "bytes_sent", "closed", "closed_error", "datagrams", "datagrams_attempted",
		"elapsed_ms", "error", "late_bytes", "local_addr", "max_datagram", "server_addr", "stage", "trace",
		"wire_bytes", "wire_bytes_in", "wire_bytes_out"}, keys)
	require.Equal(t, []string{"id", "len", "n", "ok", "probe", "t_ms"}, jsonKeys(t, full.Trace[0]))
	require.Equal(t, []string{"arrival", "from", "len", "port", "probe", "t_unix_ms"}, jsonKeys(t, Arrival{Probe: true}))
}

func jsonKeys(t *testing.T, v any) []string {
	b, err := json.Marshal(v)
	require.NoError(t, err)
	var m map[string]any
	require.NoError(t, json.Unmarshal(b, &m))
	var keys []string
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

func goldenLines(t *testing.T, name string) []string {
	t.Helper()
	f, err := os.Open(filepath.Join("testdata", name))
	require.NoError(t, err)
	defer f.Close()
	var lines []string
	s := bufio.NewScanner(f)
	s.Buffer(nil, 1<<20)
	for s.Scan() {
		lines = append(lines, s.Text())
	}
	require.NoError(t, s.Err())
	require.NotEmpty(t, lines)
	return lines
}

type syncBuffer struct {
	mu sync.Mutex
	b  []byte
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.b = append(s.b, p...)
	return len(p), nil
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return string(s.b)
}

type failingWriter struct{ short bool }

func (f failingWriter) Write(p []byte) (int, error) {
	if f.short {
		return len(p) - 1, nil
	}
	return 0, errors.New("disk full")
}

// A failed or short write of the arrival log is kept, and reported once,
// as the line the coordinator voids a batch on.
func TestArrivalLogReportsWriteFailures(t *testing.T) {
	for _, short := range []bool{false, true} {
		report := &syncBuffer{}
		l := &ArrivalLog{w: failingWriter{short: short}, report: report}
		from := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 4000}
		l.record([]byte("one"), from, 1)
		l.record([]byte("two"), from, 1)
		require.Error(t, l.Err())
		if short {
			require.ErrorIs(t, l.Err(), io.ErrShortWrite)
		}
		got := report.String()
		require.Equal(t, 1, strings.Count(got, ArrivalsErrorPrefix), got)
		require.True(t, strings.HasPrefix(got, "arrivals-error "), got)
	}
	// A report that can't be written either reaches the server's loop.
	l := newArrivalLog(failingWriter{}, failingWriter{})
	l.record([]byte("one"), &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1}, 1)
	select {
	case err := <-l.Lost():
		require.ErrorContains(t, err, "disk full")
	default:
		t.Fatal("a lost report wasn't signalled")
	}
	ok := &ArrivalLog{w: &syncBuffer{}, report: &syncBuffer{}}
	ok.record([]byte("x"), &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1}, 1)
	require.NoError(t, ok.Err())
}

// The arrival log records every datagram the socket receives, probes
// included, and keeps the probes from the reader.
func TestArrivalConnLogsAndDropsProbes(t *testing.T) {
	server, err := net.ListenPacket("udp", "127.0.0.1:0")
	require.NoError(t, err)
	defer server.Close()
	buf := &syncBuffer{}
	pc := (&ArrivalLog{w: buf}).Wrap(server)
	client, err := net.Dial("udp", server.LocalAddr().String())
	require.NoError(t, err)
	defer client.Close()
	probe := append(append([]byte(nil), probeMagic...), make([]byte, 12)...)
	for _, d := range [][]byte{[]byte("first"), probe, []byte("second")} {
		_, err := client.Write(d)
		require.NoError(t, err)
	}
	b := make([]byte, 100)
	pc.SetReadDeadline(time.Now().Add(5 * time.Second))
	for _, want := range []string{"first", "second"} {
		n, _, err := pc.ReadFrom(b)
		require.NoError(t, err)
		require.Equal(t, want, string(b[:n]))
	}
	var arrivals []Arrival
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		var a Arrival
		require.NoError(t, json.Unmarshal([]byte(line), &a))
		arrivals = append(arrivals, a)
	}
	require.Len(t, arrivals, 3)
	port := server.LocalAddr().(*net.UDPAddr).Port
	for i, d := range [][]byte{[]byte("first"), probe, []byte("second")} {
		require.Equal(t, datagramID(d), arrivals[i].ID)
		require.Equal(t, len(d), arrivals[i].Len)
		require.Equal(t, port, arrivals[i].Port)
		require.Equal(t, client.LocalAddr().String(), arrivals[i].From)
		require.Equal(t, i == 1, arrivals[i].Probe)
	}
}

// A datagram bigger than the reader's buffer, as an injected one may be
// beside quic-go's 1452 bytes, is logged whole, and the reader gets what
// fits.
func TestArrivalConnLogsWholeDatagrams(t *testing.T) {
	server, err := net.ListenPacket("udp", "127.0.0.1:0")
	require.NoError(t, err)
	defer server.Close()
	buf := &syncBuffer{}
	pc := (&ArrivalLog{w: buf}).Wrap(server)
	client, err := net.Dial("udp", server.LocalAddr().String())
	require.NoError(t, err)
	defer client.Close()
	d := make([]byte, 1900)
	for i := range d {
		d[i] = byte(i)
	}
	_, err = client.Write(d)
	require.NoError(t, err)
	b := make([]byte, 1452)
	pc.SetReadDeadline(time.Now().Add(5 * time.Second))
	n, _, err := pc.ReadFrom(b)
	require.NoError(t, err)
	require.Equal(t, 1452, n)
	require.Equal(t, d[:1452], b)
	var a Arrival
	require.NoError(t, json.Unmarshal([]byte(strings.TrimSpace(buf.String())), &a))
	require.Equal(t, 1900, a.Len)
	require.Equal(t, datagramID(d), a.ID)
}

// The counter records each datagram before writing it, and its totals
// count what the socket accepted.
func TestCounterTraces(t *testing.T) {
	a, b := net.Pipe()
	defer b.Close()
	go io.Copy(io.Discard, b)
	c := newCounter(a, true)
	_, err := c.Write([]byte("abc"))
	require.NoError(t, err)
	_, err = c.Write(bytes.Repeat([]byte{1}, 10))
	require.NoError(t, err)
	c.Close()
	_, err = c.Write([]byte("late"))
	require.ErrorIs(t, err, net.ErrClosed)
	tot := c.totals()
	require.EqualValues(t, 13, tot.out)
	require.EqualValues(t, 2, tot.dgs)
	require.EqualValues(t, 2, tot.attempted)
	require.EqualValues(t, 10, tot.maxAttempt)
	require.Len(t, tot.sent, 2)
	require.Equal(t, datagramID([]byte("abc")), tot.sent[0].ID)
	require.True(t, tot.sent[0].OK && tot.sent[1].OK)
	require.Zero(t, tot.sent[0].TMS)
}

func writeExpired(t *testing.T, certPath, keyPath, name string) {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), DNSNames: []string{name},
		NotBefore: time.Now().Add(-48 * time.Hour), NotAfter: time.Now().Add(-24 * time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &k.PublicKey, k)
	require.NoError(t, err)
	kder, err := x509.MarshalPKCS8PrivateKey(k)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644))
	require.NoError(t, os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kder}), 0o600))
}

// A failed generation leaves neither file, so the next start makes a new
// pair rather than finding half of one.
func TestServerCertWritesBothOrNeither(t *testing.T) {
	dir := t.TempDir()
	certDir := filepath.Join(dir, "missing")
	cert, key := filepath.Join(certDir, "c.pem"), filepath.Join(dir, "k.pem")
	_, _, err := serverCert(cert, key, "blocked.example")
	require.Error(t, err)
	left, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Empty(t, left, "nothing of the failed attempt is left")
	require.NoError(t, os.Mkdir(certDir, 0o700))
	c, k, err := serverCert(cert, key, "blocked.example")
	require.NoError(t, err)
	onDisk, err := os.ReadFile(cert)
	require.NoError(t, err)
	require.Equal(t, c, onDisk)
	onDisk, err = os.ReadFile(key)
	require.NoError(t, err)
	require.Equal(t, k, onDisk)
	st, err := os.Stat(key)
	require.NoError(t, err)
	// Windows reports writable files as 0666.
	if runtime.GOOS != "windows" {
		require.Equal(t, os.FileMode(0o600), st.Mode().Perm())
	}
	left, err = os.ReadDir(certDir)
	require.NoError(t, err)
	require.Len(t, left, 1, "no temporary file is left")
}

// One file can't hold both: writing the certificate would replace the key,
// even when the two paths are spelled differently.
func TestServerCertRefusesOnePathForBoth(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "sub")
	require.NoError(t, os.Mkdir(sub, 0o700))
	pair := filepath.Join(sub, "pair.pem")
	others := []string{pair}
	if alias := filepath.Join(dir, "alias"); os.Symlink(sub, alias) == nil {
		others = append(others, filepath.Join(alias, "pair.pem"))
	}
	for _, key := range others {
		_, _, err := serverCert(pair, key, "blocked.example")
		require.ErrorContains(t, err, "the same file")
		left, err := os.ReadDir(sub)
		require.NoError(t, err)
		require.Empty(t, left, "nothing of the refused pair is left")
	}
}

// A server that loses the race to write the pair leaves the winner's alone.
func TestWritePairLeavesAnotherServersPair(t *testing.T) {
	dir := t.TempDir()
	cert, key := filepath.Join(dir, "c.pem"), filepath.Join(dir, "k.pem")
	c, k, err := serverCert(cert, key, "blocked.example")
	require.NoError(t, err)
	c2, k2, err := selfSigned("blocked.example")
	require.NoError(t, err)
	require.ErrorIs(t, writePair(cert, c2, key, k2), fs.ErrExist)
	for path, want := range map[string][]byte{cert: c, key: k} {
		got, err := os.ReadFile(path)
		require.NoError(t, err)
		require.Equal(t, want, got)
	}
	left, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, left, 2, "no temporary file is left")
}

func TestCheckTimeouts(t *testing.T) {
	require.NoError(t, checkTimeouts(time.Second, Late{}))
	require.NoError(t, checkTimeouts(time.Second, Late{After: time.Second, Timeout: time.Second}))
	require.NoError(t, checkTimeouts(time.Second, Late{Timeout: 0}), "no late exchange, no late timeout needed")
	require.ErrorContains(t, checkTimeouts(0, Late{}), "--timeout")
	require.ErrorContains(t, checkTimeouts(-time.Second, Late{}), "--timeout")
	require.ErrorContains(t, checkTimeouts(time.Second, Late{After: time.Second}), "--late-timeout")
	require.ErrorContains(t, checkTimeouts(time.Second, Late{After: -time.Second, Timeout: time.Second}), "--late-after")
}

// heldRead is a socket whose reads block until release, then return n
// bytes, and whose Close doesn't release them.
type heldRead struct {
	net.Conn
	started chan struct{}
	release chan int
}

func (h *heldRead) Read(b []byte) (int, error) {
	close(h.started)
	return <-h.release, nil
}

func (h *heldRead) Close() error { return nil }

// A read in flight at Close is counted: the snapshot waits for it.
func TestCounterWaitsForAReadInFlight(t *testing.T) {
	h := &heldRead{started: make(chan struct{}), release: make(chan int)}
	c := newCounter(h, false)
	go c.Read(make([]byte, 100))
	<-h.started
	c.Close()
	_, err := c.Read(make([]byte, 1))
	require.ErrorIs(t, err, net.ErrClosed, "no read is admitted after Close")
	got := make(chan totals, 1)
	go func() { got <- c.totals() }()
	select {
	case <-got:
		t.Fatal("the snapshot didn't wait for the read in flight")
	case <-time.After(50 * time.Millisecond):
	}
	h.release <- 42
	select {
	case tot := <-got:
		require.EqualValues(t, 42, tot.in)
	case <-time.After(5 * time.Second):
		t.Fatal("the snapshot never returned")
	}
}

func TestParsePorts(t *testing.T) {
	got, err := parsePorts("24101, 24102")
	require.NoError(t, err)
	require.Equal(t, []int{24101, 24102}, got)
	for _, bad := range []string{"0", "70000", "x", "1,1"} {
		_, err := parsePorts(bad)
		require.Error(t, err, bad)
	}
	got, err = parsePorts("")
	require.NoError(t, err)
	require.Nil(t, got)
}

func TestCheckBytes(t *testing.T) {
	require.NoError(t, checkBytes(MinBytes))
	require.NoError(t, checkBytes(MaxBytes))
	require.Error(t, checkBytes(MinBytes-1))
	require.Error(t, checkBytes(MaxBytes+1))
}

func TestPlainClientHelloSetsTheSwitch(t *testing.T) {
	t.Setenv(plainClientHelloEnv, "")
	plainClientHello()
	require.Equal(t, "1", os.Getenv("QUIC_GO_DISABLE_CLIENTHELLO_SCRAMBLING"))
}

// The server makes a certificate for the SNI when it has none, loads the
// same one again, and refuses half a pair or one for another name.
func TestServerCert(t *testing.T) {
	dir := t.TempDir()
	cert, key := filepath.Join(dir, "c.pem"), filepath.Join(dir, "k.pem")
	c1, k1, err := serverCert(cert, key, "blocked.example")
	require.NoError(t, err)
	require.NoError(t, checkCert(c1, "blocked.example"))
	st, err := os.Stat(key)
	require.NoError(t, err)
	// Windows reports writable files as 0666.
	if runtime.GOOS != "windows" {
		require.Equal(t, os.FileMode(0o600), st.Mode().Perm())
	}
	c2, k2, err := serverCert(cert, key, "blocked.example")
	require.NoError(t, err)
	require.Equal(t, c1, c2)
	require.Equal(t, k1, k2)
	_, _, err = serverCert(cert, key, "other.example")
	require.ErrorContains(t, err, "other.example")
	require.NoError(t, os.Remove(key))
	_, _, err = serverCert(cert, key, "blocked.example")
	require.ErrorContains(t, err, "only one of")

	// A pair past its validity is refused, saying how to replace it.
	writeExpired(t, cert, key, "blocked.example")
	_, _, err = serverCert(cert, key, "blocked.example")
	require.ErrorContains(t, err, "not now: delete it")
	_, _, err = serverCert("", key, "blocked.example")
	require.Error(t, err)
}
