//go:build with_quic

package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hkdf"
	cryptorand "crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/binary"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/getlantern/glamour"
	"github.com/sagernet/quic-go"
	qtls "github.com/sagernet/sing-quic"
	"github.com/stretchr/testify/require"
)

const sni = "blocked.example"

func TestMain(m *testing.M) {
	if os.Getenv("GLAMOUR_EVAL_CHILD") == "1" {
		// Run as glamour-eval itself, with this process's own arguments,
		// for tests of the command.
		main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func builtin(t *testing.T, name string) []byte {
	t.Helper()
	b, err := glamour.BuiltinJSON(name)
	require.NoError(t, err)
	return b
}

const emptySpec = `{"shaping":1}`

func job(spec []byte) Job {
	return Job{Spec: spec, Key: harnessSecret, SNI: sni, Bytes: MinBytes, Timeout: 10 * time.Second}
}

// testServer is a glamour-eval server in this process on n ports of
// 127.0.0.1, with its arrival log in a buffer.
type testServer struct {
	addrs    []*net.UDPAddr
	certPEM  []byte
	arrivals *syncBuffer
	report   *syncBuffer
	closers  []io.Closer
}

func startServer(t *testing.T, spec []byte, n int) *testServer {
	t.Helper()
	certPEM, keyPEM, err := selfSigned(sni)
	require.NoError(t, err)
	return startServerWith(t, spec, n, certPEM, keyPEM)
}

func startServerWith(t *testing.T, spec []byte, n int, certPEM, keyPEM []byte) *testServer {
	t.Helper()
	prog, err := glamour.CompileJSON(spec, glamour.CompileOptions{})
	require.NoError(t, err)
	s := &testServer{certPEM: certPEM, arrivals: &syncBuffer{}, report: &syncBuffer{}}
	log := &ArrivalLog{w: s.arrivals, report: s.report}
	for range n {
		pc, err := listenUDP("127.0.0.1:0")
		require.NoError(t, err)
		srv, err := Serve(prog, harnessSecret, certPEM, keyPEM, log.Wrap(pc))
		require.NoError(t, err)
		s.closers = append(s.closers, srv, pc)
		s.addrs = append(s.addrs, pc.LocalAddr().(*net.UDPAddr))
	}
	t.Cleanup(s.close)
	return s
}

func (s *testServer) close() {
	for _, c := range s.closers {
		c.Close()
	}
}

func (s *testServer) arrived() map[string]Arrival {
	out := map[string]Arrival{}
	for _, line := range strings.Split(strings.TrimSpace(s.arrivals.String()), "\n") {
		if line == "" {
			continue
		}
		var a Arrival
		if json.Unmarshal([]byte(line), &a) == nil {
			out[a.ID] = a
		}
	}
	return out
}

func runJob(t *testing.T, j Job, s *testServer) []Result {
	t.Helper()
	var out bytes.Buffer
	_, err := runClient(j, s.addrs, &out)
	require.NoError(t, err)
	return parseResults(t, out.String())
}

func parseResults(t *testing.T, out string) []Result {
	t.Helper()
	var rs []Result
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if !strings.HasPrefix(line, "{") {
			continue
		}
		var r Result
		require.NoError(t, json.Unmarshal([]byte(line), &r), line)
		rs = append(rs, r)
	}
	return rs
}

func requireDone(t *testing.T, r Result, late bool) {
	t.Helper()
	require.Equal(t, StageDone, r.Stage, "%+v", r)
	require.Empty(t, r.Error)
	require.True(t, r.ByteExact)
	require.Equal(t, r.BytesSent, r.BytesEchoed)
	require.GreaterOrEqual(t, r.WireOut, int64(r.BytesSent), "the wire carries at least the payload out")
	require.GreaterOrEqual(t, r.WireIn, int64(r.BytesSent), "and back")
	require.Equal(t, r.WireOut+r.WireIn, r.WireBytes)
	require.Positive(t, r.Datagrams)
	require.LessOrEqual(t, r.MaxDatagram, int64(1232))
	require.NotEmpty(t, r.LocalAddr)
	if late {
		require.Equal(t, LateBytes, r.LateBytes)
	} else {
		require.Zero(t, r.LateBytes)
	}
}

// Client to server on loopback: the unshaped control and a client_only
// spec complete every stage, late exchange included, and the bytes come
// back. With probes, every datagram the client's socket accepted reached
// the server's log under the same digest, probes marked, and only the
// probes are missing from what the server's QUIC saw.
func TestClientToServer(t *testing.T) {
	for name, spec := range map[string][]byte{
		"unshaped control":  []byte(emptySpec),
		"client_only":       builtin(t, "pre-initial-junk"),
		"client_only split": builtin(t, "initial-split"),
	} {
		t.Run(name, func(t *testing.T) {
			prog, err := glamour.CompileJSON(spec, glamour.CompileOptions{})
			require.NoError(t, err)
			require.Equal(t, glamour.ClientOnly, prog.Class())
			s := startServer(t, spec, 2)
			j := job(spec)
			j.CertPEM = s.certPEM
			j.Late = Late{After: 300 * time.Millisecond, Timeout: 5 * time.Second}
			j.Trace = Trace{On: true, Probe: true}
			rs := runJob(t, j, s)
			require.Len(t, rs, 2)
			// The server may still be reading the last datagrams.
			require.Eventually(t, func() bool {
				arrived := s.arrived()
				for _, r := range rs {
					for _, d := range r.Trace {
						if _, ok := arrived[d.ID]; !ok {
							return false
						}
					}
				}
				return true
			}, 5*time.Second, 20*time.Millisecond, "a datagram the client sent was never logged")
			arrived := s.arrived()
			for i, r := range rs {
				requireDone(t, r, true)
				require.Equal(t, s.addrs[i].String(), r.ServerAddr)
				require.NotEmpty(t, r.Trace)
				probes := 0
				for _, d := range r.Trace {
					require.True(t, d.OK)
					a, ok := arrived[d.ID]
					require.True(t, ok, "datagram %d never logged", d.N)
					require.Equal(t, d.Len, a.Len)
					require.Equal(t, d.Probe, a.Probe)
					require.Equal(t, s.addrs[i].Port, a.Port)
					require.Equal(t, r.LocalAddr, a.From)
					if d.Probe {
						probes++
					}
				}
				require.Positive(t, probes, "a 300 ms wait outlasts the first probe")
				require.EqualValues(t, len(r.Trace), r.Attempted)
			}
			require.Empty(t, s.report.String())
		})
	}
}

// A stock_compatible spec runs against the stock inbound's own obfs,
// keyed with the spec's key.
func TestStockCompatible(t *testing.T) {
	spec := builtin(t, "salamander-compat")
	s := startServer(t, spec, 1)
	j := job(spec)
	j.CertPEM = s.certPEM
	rs := runJob(t, j, s)
	require.Len(t, rs, 1)
	requireDone(t, rs[0], false)

	j.Key = []byte("another key")
	rs = runJob(t, j, s)
	require.Equal(t, StageHandshake, rs[0].Stage, "a key the server's obfs doesn't share can't connect")
}

// An echo that comes back changed fails the run at the transfer, though
// every byte came back.
func TestEchoMustMatch(t *testing.T) {
	old := echoStream
	echoStream = func(conn net.Conn) error {
		b := make([]byte, 32<<10)
		for {
			n, err := conn.Read(b)
			if n > 0 {
				b[0] ^= 1
				if _, werr := conn.Write(b[:n]); werr != nil {
					return werr
				}
			}
			if err != nil {
				return err
			}
		}
	}
	t.Cleanup(func() { echoStream = old })
	s := startServer(t, []byte(emptySpec), 1)
	j := job([]byte(emptySpec))
	j.CertPEM = s.certPEM
	r := runJob(t, j, s)[0]
	require.Equal(t, StageTransfer, r.Stage)
	require.Equal(t, r.BytesSent, r.BytesEchoed)
	require.False(t, r.ByteExact)
	require.Contains(t, r.Error, "echo differs")
}

// The loopback mode runs one transfer to a server in the process.
func TestLoopback(t *testing.T) {
	requireDone(t, Loopback(job([]byte(emptySpec))), false)
	unkeyed := job([]byte(emptySpec))
	unkeyed.Key = nil
	requireDone(t, Loopback(unkeyed), false)
	r := Loopback(job(builtin(t, "initial-decoy")))
	require.Equal(t, StageCompile, r.Stage)
	require.Contains(t, r.Error, "spec class engine")
}

// A zero timeout, or a zero late timeout with a late exchange, would fail
// every run at once as the censor's drop would: the job, a run and the
// command refuse it as an argument.
func TestZeroTimeoutsAreArgs(t *testing.T) {
	s := startServer(t, []byte(emptySpec), 1)
	for name, mod := range map[string]func(*Job){
		"timeout":      func(j *Job) { j.Timeout = 0 },
		"late timeout": func(j *Job) { j.Late = Late{After: time.Second} },
	} {
		j := job([]byte(emptySpec))
		j.CertPEM = s.certPEM
		mod(&j)
		var out bytes.Buffer
		ok, err := runClient(j, []*net.UDPAddr{s.addrs[0], s.addrs[0]}, &out)
		require.NoError(t, err)
		require.False(t, ok)
		rs := parseResults(t, out.String())
		require.Len(t, rs, 1, "%s: the job fails once, before its runs", name)
		require.Equal(t, StageArgs, rs[0].Stage, name)
		require.Zero(t, rs[0].WireBytes, name)
		require.Equal(t, StageArgs, j.Run(s.addrs[0]).Stage, name)
		require.Equal(t, StageArgs, Loopback(j).Stage, name)
	}
	dir := t.TempDir()
	spec := filepath.Join(dir, "spec.json")
	require.NoError(t, os.WriteFile(spec, []byte(emptySpec), 0o600))
	for _, args := range [][]string{{"--timeout", "0s"}, {"--late-after", "1s", "--late-timeout", "0s"}} {
		cmd := exec.Command(os.Args[0], append([]string{"client", "--spec", spec, "--server", "127.0.0.1:9", "--sni", sni,
			"--cert", filepath.Join(dir, "none.pem")}, args...)...)
		cmd.Env = append(os.Environ(), "GLAMOUR_EVAL_CHILD=1")
		stderr, err := cmd.CombinedOutput()
		var ee *exec.ExitError
		require.ErrorAs(t, err, &ee)
		require.Equal(t, 2, ee.ExitCode(), string(stderr))
		require.Contains(t, string(stderr), "timeout must be above 0")
	}
}

// A spec hysteria2x refuses fails the job at once, with one compile-stage
// line naming why, as a spec that doesn't compile does in glamour-loop,
// and the server refuses it at its spec's side.
func TestRefusedSpec(t *testing.T) {
	for spec, want := range map[string]string{
		string(builtin(t, "initial-decoy")):                      "spec class engine",
		`{"shaping":1,"bogus":1}`:                                "unknown field",
		`{"shaping":1,"transport":{"quic":{"versions":["v2"]}}}`: "transport knobs",
		"":       "empty spec",
		" \n\t ": "empty spec",
	} {
		var out bytes.Buffer
		j := job([]byte(spec))
		j.Key = nil // --key '', valid for an unkeyed spec
		j.CertPEM, _, _ = selfSigned(sni)
		ok, err := runClient(j, []*net.UDPAddr{{IP: net.IPv4(127, 0, 0, 1), Port: 9}, {IP: net.IPv4(127, 0, 0, 1), Port: 10}}, &out)
		require.NoError(t, err)
		require.False(t, ok)
		rs := parseResults(t, out.String())
		require.Len(t, rs, 1, out.String())
		require.Equal(t, StageCompile, rs[0].Stage)
		require.Contains(t, rs[0].Error, want)
		require.Zero(t, rs[0].WireBytes)
	}
	prog, err := glamour.CompileJSON(builtin(t, "initial-decoy"), glamour.CompileOptions{})
	require.NoError(t, err)
	pc, err := listenUDP("127.0.0.1:0")
	require.NoError(t, err)
	defer pc.Close()
	certPEM, keyPEM, err := selfSigned(sni)
	require.NoError(t, err)
	_, err = Serve(prog, harnessSecret, certPEM, keyPEM, pc)
	require.Equal(t, StageServe, stageOf(err, ""))
	require.ErrorContains(t, err, "normalizer")

	// The server refuses what the client's outbound refuses, by its check.
	prog, err = glamour.CompileJSON([]byte(`{"shaping":1,"transport":{"quic":{"versions":["v2"]}}}`), glamour.CompileOptions{})
	require.NoError(t, err)
	_, err = Serve(prog, harnessSecret, certPEM, keyPEM, pc)
	require.Equal(t, StageServe, stageOf(err, ""))
	require.ErrorContains(t, err, "transport knobs")
}

// The server command refuses such a spec at the serve stage, with the
// reason on stdout, and exits 1 without saying it's ready.
func TestServerRefusesWhatTheClientWould(t *testing.T) {
	dir := t.TempDir()
	spec := filepath.Join(dir, "spec.json")
	require.NoError(t, os.WriteFile(spec, []byte(`{"shaping":1,"transport":{"quic":{"versions":["v2"]}}}`), 0o600))
	cmd := exec.Command(os.Args[0], "server", "--spec", spec, "--listen", "127.0.0.1:0", "--sni", sni,
		"--cert", filepath.Join(dir, "c.pem"), "--cert-key", filepath.Join(dir, "k.pem"))
	cmd.Env = append(os.Environ(), "GLAMOUR_EVAL_CHILD=1")
	out, err := cmd.Output()
	var ee *exec.ExitError
	require.ErrorAs(t, err, &ee)
	require.Equal(t, 1, ee.ExitCode())
	require.NotContains(t, string(out), "ready")
	rs := parseResults(t, string(out))
	require.Len(t, rs, 1, string(out))
	require.Equal(t, StageServe, rs[0].Stage)
	require.Contains(t, rs[0].Error, "transport knobs")
}

// A certificate file the client can't pin from, empty, not PEM, or with
// more than one certificate, fails the job
// before any traffic: sing-box would trust the system's CAs instead.
func TestUnpinnableCert(t *testing.T) {
	s := startServer(t, []byte(emptySpec), 1)
	own, _, err := selfSigned(sni)
	require.NoError(t, err)
	// The key block's markers are built at run time, so secret scanners
	// don't take the placeholder for a key.
	keyBlock := "-----BEGIN " + "PRIVATE KEY-----\nAAAA\n-----END " + "PRIVATE KEY-----\n"
	for _, cert := range []string{"", "not a certificate", keyBlock,
		string(own) + string(own), string(own) + string(s.certPEM),
		"-----BEGIN CERTIFICATE-----\n!!!!\n-----END CERTIFICATE-----\n" + string(own),
		"junk\n" + string(own), " " + string(own)} {
		j := job([]byte(emptySpec))
		j.CertPEM = []byte(cert)
		var out bytes.Buffer
		ok, err := runClient(j, []*net.UDPAddr{s.addrs[0], s.addrs[0]}, &out)
		require.NoError(t, err)
		require.False(t, ok)
		rs := parseResults(t, out.String())
		require.Len(t, rs, 1, "the job fails once, before its runs")
		require.Equal(t, StageArgs, rs[0].Stage)
		require.Contains(t, rs[0].Error, "--cert")
		require.Zero(t, rs[0].WireBytes)
		r := j.Run(s.addrs[0])
		require.Equal(t, StageArgs, r.Stage)
	}
	time.Sleep(100 * time.Millisecond)
	require.Empty(t, s.arrived(), "nothing reached the server")
}

// issue makes a certificate for sni, signed by parent's key, or
// self-signed when parent is nil; ca makes it a CA.
func issue(t *testing.T, parent *x509.Certificate, parentKey crypto.Signer, ca bool) (*x509.Certificate, crypto.Signer, []byte, []byte) {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), cryptorand.Reader)
	require.NoError(t, err)
	serial, err := cryptorand.Int(cryptorand.Reader, big.NewInt(1<<62))
	require.NoError(t, err)
	tmpl := &x509.Certificate{SerialNumber: serial, DNSNames: []string{sni},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: ca, IsCA: ca}
	if parent == nil {
		parent, parentKey = tmpl, k
	}
	der, err := x509.CreateCertificate(cryptorand.Reader, tmpl, parent, &k.PublicKey, parentKey)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	kder, err := x509.MarshalPKCS8PrivateKey(k)
	require.NoError(t, err)
	return cert, k, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kder})
}

// v1Cert makes an X.509 v1 certificate, which has no extensions and so no
// basic constraints: Go would let one in a root pool sign others.
func v1Cert(t *testing.T) (*x509.Certificate, crypto.Signer, []byte, []byte) {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), cryptorand.Reader)
	require.NoError(t, err)
	name, err := asn1.Marshal(pkix.Name{CommonName: sni}.ToRDNSequence())
	require.NoError(t, err)
	spki, err := x509.MarshalPKIXPublicKey(&k.PublicKey)
	require.NoError(t, err)
	alg := pkix.AlgorithmIdentifier{Algorithm: asn1.ObjectIdentifier{1, 2, 840, 10045, 4, 3, 2}}
	type validity struct{ NotBefore, NotAfter time.Time }
	tbs, err := asn1.Marshal(struct {
		Serial   *big.Int
		Alg      pkix.AlgorithmIdentifier
		Issuer   asn1.RawValue
		Validity validity
		Subject  asn1.RawValue
		Key      asn1.RawValue
	}{big.NewInt(7), alg, asn1.RawValue{FullBytes: name},
		validity{time.Now().Add(-time.Hour).UTC().Truncate(time.Second), time.Now().Add(time.Hour).UTC().Truncate(time.Second)},
		asn1.RawValue{FullBytes: name}, asn1.RawValue{FullBytes: spki}})
	require.NoError(t, err)
	digest := sha256.Sum256(tbs)
	sig, err := ecdsa.SignASN1(cryptorand.Reader, k, digest[:])
	require.NoError(t, err)
	der, err := asn1.Marshal(struct {
		TBS asn1.RawValue
		Alg pkix.AlgorithmIdentifier
		Sig asn1.BitString
	}{asn1.RawValue{FullBytes: tbs}, alg, asn1.BitString{Bytes: sig, BitLength: 8 * len(sig)}})
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	require.Equal(t, 1, cert.Version)
	kder, err := x509.MarshalPKCS8PrivateKey(k)
	require.NoError(t, err)
	return cert, k, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kder})
}

// The pin is the server's key, exactly. Whatever the pinned certificate is,
// v3, v1 or a CA, the server whose certificate it is connects, and a server
// presenting a certificate it signed doesn't, its chain included; nor does
// one with another key for the same name.
func TestPinIsTheKey(t *testing.T) {
	v3, v3Key, v3PEM, v3KeyPEM := issue(t, nil, nil, false)
	v1, v1Key, v1PEM, v1KeyPEM := v1Cert(t)
	ca, caKey, caPEM, caKeyPEM := issue(t, nil, nil, true)
	for name, p := range map[string]struct {
		cert        *x509.Certificate
		key         crypto.Signer
		pem, keyPEM []byte
	}{"v3": {v3, v3Key, v3PEM, v3KeyPEM}, "v1": {v1, v1Key, v1PEM, v1KeyPEM}, "CA": {ca, caKey, caPEM, caKeyPEM}} {
		t.Run(name, func(t *testing.T) {
			j := job([]byte(emptySpec))
			j.CertPEM = p.pem
			s := startServerWith(t, []byte(emptySpec), 1, p.pem, p.keyPEM)
			requireDone(t, runJob(t, j, s)[0], false)

			_, _, childPEM, childKey := issue(t, p.cert, p.key, false)
			chain := append(append([]byte(nil), childPEM...), p.pem...)
			s = startServerWith(t, []byte(emptySpec), 1, chain, childKey)
			r := runJob(t, j, s)[0]
			require.Equal(t, StageHandshake, r.Stage, "a certificate the pinned one signed")
			require.Contains(t, r.Error, "unrecognized remote public key")

			_, _, otherPEM, otherKey := issue(t, nil, nil, false)
			s = startServerWith(t, []byte(emptySpec), 1, otherPEM, otherKey)
			r = runJob(t, j, s)[0]
			require.Equal(t, StageHandshake, r.Stage, "another key for the same name")
			require.Contains(t, r.Error, "unrecognized remote public key")
		})
	}
}

// errWriter fails every write, as a full disk does.
type errWriter struct{ n int }

func (w *errWriter) Write(p []byte) (int, error) {
	w.n++
	return 0, errors.New("no space left on device")
}

// A result that can't be written fails the job, which stops there, rather
// than lose it and report success.
func TestOutputFailureFailsTheJob(t *testing.T) {
	s := startServer(t, []byte(emptySpec), 2)
	j := job([]byte(emptySpec))
	j.CertPEM = s.certPEM
	w := &errWriter{}
	_, err := runClient(j, s.addrs, w)
	require.ErrorContains(t, err, "no space left")
	require.Equal(t, 1, w.n, "the job stops at the first lost line")

	j.CertPEM = nil
	_, err = runClient(j, s.addrs, &errWriter{})
	require.Error(t, err, "the args line too")
}

// The client trusts only the pinned key. The key pin, like sing-box's,
// checks neither the certificate's name nor its dates: the SNI the client
// sends is the censor's to read, and the pin alone decides.
func TestPinning(t *testing.T) {
	s := startServer(t, []byte(emptySpec), 1)
	other, _, err := selfSigned(sni)
	require.NoError(t, err)
	j := job([]byte(emptySpec))
	j.CertPEM = other
	rs := runJob(t, j, s)
	require.Equal(t, StageHandshake, rs[0].Stage)
	require.Contains(t, rs[0].Error, "unrecognized remote public key")

	j.CertPEM = s.certPEM
	j.SNI = "other.example"
	requireDone(t, runJob(t, j, s)[0], false)
}

// dropAfter is a socket that delivers its first n writes and silently
// drops the rest, as a censor's drop does once it begins.
type dropAfter struct {
	net.Conn
	n    *atomic.Int64
	cut  *atomic.Bool
	left int64
}

func (d *dropAfter) Write(b []byte) (int, error) {
	if d.cut.Load() || d.n.Add(1) > d.left {
		return len(b), nil
	}
	return d.Conn.Write(b)
}

func blockSockets(t *testing.T, after int64, cut *atomic.Bool) {
	t.Helper()
	old := wrapSocket
	wrapSocket = func(c net.Conn) net.Conn { return &dropAfter{Conn: c, n: &atomic.Int64{}, cut: cut, left: after} }
	t.Cleanup(func() { wrapSocket = old })
}

// A run the censor drops from its first datagram fails at the handshake
// with a timeout, having sent traffic: what circumvolve's drop_failure
// asks of the failing control.
func TestDroppedRunFailsAsADrop(t *testing.T) {
	s := startServer(t, []byte(emptySpec), 1)
	blockSockets(t, 0, &atomic.Bool{})
	j := job([]byte(emptySpec))
	j.CertPEM = s.certPEM
	j.Timeout = 2 * time.Second
	start := time.Now()
	rs := runJob(t, j, s)
	require.Less(t, time.Since(start), 8*time.Second)
	r := rs[0]
	require.Equal(t, StageHandshake, r.Stage)
	require.Positive(t, r.WireOut)
	err := strings.ToLower(r.Error)
	require.True(t, strings.Contains(err, "timeout") || strings.Contains(err, "deadline exceeded"), r.Error)
	require.NotContains(t, err, "refused")
}

// A block that begins after the transfer fails the late exchange.
func TestLateBlockFailsTheLateExchange(t *testing.T) {
	s := startServer(t, []byte(emptySpec), 1)
	cut := &atomic.Bool{}
	blockSockets(t, 1<<40, cut)
	old := beforeLate
	beforeLate = func() { cut.Store(true) }
	t.Cleanup(func() { beforeLate = old })
	j := job([]byte(emptySpec))
	j.CertPEM = s.certPEM
	j.Late = Late{After: 100 * time.Millisecond, Timeout: time.Second}
	r := runJob(t, j, s)[0]
	require.Equal(t, StageLate, r.Stage)
	require.True(t, r.ByteExact)
	require.Contains(t, r.Error, "late exchange: ")
	require.Contains(t, strings.ToLower(r.Error), "deadline exceeded")
	require.Empty(t, r.Closed, "the connection was still open")
	require.Empty(t, r.ClosedError)
}

// cutBoth is a socket that, once cut, loses every datagram both ways. With
// one way blocked, what the server sends again restarts the client's idle
// timer, so when it idles out can't be told.
type cutBoth struct {
	net.Conn
	cut *atomic.Bool
}

func (c *cutBoth) Write(b []byte) (int, error) {
	if c.cut.Load() {
		return len(b), nil
	}
	return c.Conn.Write(b)
}

func (c *cutBoth) Read(b []byte) (int, error) {
	for {
		n, err := c.Conn.Read(b)
		if err != nil || !c.cut.Load() {
			return n, err
		}
	}
}

// A block the connection doesn't outlive leaves it to idle out, which the
// result tells from a server that closed it.
func TestABlockedConnectionIdlesOut(t *testing.T) {
	oldQUIC, oldLate := serverQUIC, beforeLate
	t.Cleanup(func() { serverQUIC, beforeLate = oldQUIC, oldLate })
	// Both ends take the shorter timeout, and 5 s is the least quic-go takes
	// from its peer.
	serverQUIC.IdleTimeout = 5 * time.Second
	s := startServer(t, []byte(emptySpec), 1)
	cut := &atomic.Bool{}
	oldWrap := wrapSocket
	wrapSocket = func(c net.Conn) net.Conn { return &cutBoth{c, cut} }
	t.Cleanup(func() { wrapSocket = oldWrap })
	beforeLate = func() { cut.Store(true) }
	j := job([]byte(emptySpec))
	j.CertPEM = s.certPEM
	// Shorter than the wait: the watch must outlast the transfer's deadline.
	j.Timeout = 5 * time.Second
	// The keepalive sent half a timeout into the block restarts the timer.
	j.Late = Late{After: 8500 * time.Millisecond, Timeout: time.Second}
	r := runJob(t, j, s)[0]
	require.Equal(t, StageLate, r.Stage, "%+v", r)
	require.Equal(t, "late exchange: "+errOneFlow.Error(), r.Error)
	require.Equal(t, ClosedIdle, r.Closed)
	require.Contains(t, r.ClosedError, "no recent network activity")
}

// A block of the client's packets that lifts once the server has idled out,
// while what the server sent kept the client's end open, ends in a reset.
func TestABlockThatLiftsEndsInAReset(t *testing.T) {
	oldQUIC, oldLate := serverQUIC, beforeLate
	t.Cleanup(func() { serverQUIC, beforeLate = oldQUIC, oldLate })
	serverQUIC.IdleTimeout = 5 * time.Second
	s := startServer(t, []byte(emptySpec), 1)
	cut := &atomic.Bool{}
	blockSockets(t, 1<<40, cut)
	beforeLate = func() {
		// Once the transfer's last acks are through, the server is quiet until
		// its keepalive at 2.5 s, and idles out 5 s after that. What it sends
		// again meanwhile keeps the client open past 10 s.
		time.Sleep(500 * time.Millisecond)
		cut.Store(true)
		time.AfterFunc(8500*time.Millisecond, func() { cut.Store(false) })
	}
	j := job([]byte(emptySpec))
	j.CertPEM = s.certPEM
	j.Late = Late{After: 9 * time.Second, Timeout: time.Second}
	r := runJob(t, j, s)[0]
	require.Equal(t, StageLate, r.Stage, "%+v", r)
	require.Equal(t, ClosedReset, r.Closed, "%+v", r)
}

// A server that goes away during the transfer is told from a drop there
// too, and beneath an obfs, whose socket must pass the refusal on.
func TestAServerGoneMidTransferIsUnreachable(t *testing.T) {
	for name, spec := range map[string][]byte{"empty": []byte(emptySpec), "salamander-compat": builtin(t, "salamander-compat")} {
		t.Run(name, func(t *testing.T) {
			s := startServer(t, spec, 1)
			old, called := echoStream, make(chan struct{})
			echoStream = func(net.Conn) error { close(called); s.close(); return nil }
			t.Cleanup(func() { echoStream = old })
			j := job(spec)
			j.CertPEM = s.certPEM
			r := runJob(t, j, s)[0]
			<-called // before the hook is put back
			require.Equal(t, StageTransfer, r.Stage, "%+v", r)
			require.Equal(t, ClosedUnreachable, r.Closed, "%+v", r)
		})
	}
}

// A run whose connection outlives a long wait has nothing to report.
func TestAConnectionThatLastsReportsNoClose(t *testing.T) {
	s := startServer(t, []byte(emptySpec), 1)
	j := job([]byte(emptySpec))
	j.CertPEM = s.certPEM
	j.Late = Late{After: 300 * time.Millisecond, Timeout: 2 * time.Second}
	r := runJob(t, j, s)[0]
	requireDone(t, r, true)
	require.Empty(t, r.Closed+r.ClosedError)
}

func TestCloseCause(t *testing.T) {
	app := func(remote bool) error { return &quic.ApplicationError{Remote: remote, ErrorCode: 0x100} }
	transport := func(remote bool) error { return &quic.TransportError{Remote: remote, ErrorCode: quic.InternalError} }
	for _, c := range []struct {
		err  error
		want string
	}{
		{&quic.IdleTimeoutError{}, ClosedIdle},
		{app(true), ClosedPeer}, {transport(true), ClosedPeer}, {&quic.StatelessResetError{}, ClosedReset},
		{app(false), ClosedLocal}, {transport(false), ClosedLocal},
		{&net.OpError{Op: "read", Err: syscall.ECONNREFUSED}, ClosedUnreachable},
		{&net.OpError{Op: "write", Err: syscall.EHOSTUNREACH}, ClosedUnreachable},
		{&net.OpError{Op: "read", Err: syscall.ENETUNREACH}, ClosedUnreachable},
		{&net.OpError{Op: "read", Err: syscall.EHOSTDOWN}, ClosedUnreachable},
		{&net.OpError{Op: "read", Err: syscall.EACCES}, ClosedUnreachable},
		{&net.OpError{Op: "read", Err: syscall.EPROTO}, ClosedUnreachable},
		{&net.OpError{Op: "read", Err: syscall.ENOPROTOOPT}, ClosedUnreachable},
		{&net.OpError{Op: "write", Err: syscall.EPERM}, ClosedLocal},
		{&net.OpError{Op: "read", Err: syscall.ENETDOWN}, ClosedLocal},
		// Of the stream, or our own deadline: the connection is open.
		{nil, ""}, {io.EOF, ""}, {os.ErrDeadlineExceeded, ""}, {context.DeadlineExceeded, ""},
		{&quic.StreamError{Remote: true}, ""}, {errors.New("remote error: no"), ""},
	} {
		require.Equal(t, c.want, closeCause(c.err), "%v", c.err)
		if c.err != nil {
			require.Equal(t, c.want, closeCause(qtls.WrapError(c.err)), "wrapped %v", c.err)
		}
	}
}

// A run is one flow: when its connection dies before the late exchange,
// the exchange fails rather than dial a new socket.
func TestLateExchangeStaysOnTheRunsFlow(t *testing.T) {
	s := startServer(t, []byte(emptySpec), 1)
	old := beforeLate
	beforeLate = s.close
	t.Cleanup(func() { beforeLate = old })
	j := job([]byte(emptySpec))
	j.CertPEM = s.certPEM
	j.Late = Late{After: 500 * time.Millisecond, Timeout: 2 * time.Second}
	r := runJob(t, j, s)[0]
	require.Equal(t, StageLate, r.Stage, "%+v", r)
	// The client learns the server is gone before the exchange, and is
	// refused a second socket, or from the exchange's own first datagram.
	require.Contains(t, r.Error, "late exchange: ")
	require.Contains(t, r.Error, "refused")
	require.Equal(t, ClosedUnreachable, r.Closed, "%+v", r)
	require.NotEmpty(t, r.ClosedError)
}

// capture records every datagram a run's socket writes.
type capture struct {
	net.Conn
	mu   *sync.Mutex
	sent *[][]byte
}

func (c *capture) Write(b []byte) (int, error) {
	c.mu.Lock()
	*c.sent = append(*c.sent, bytes.Clone(b))
	c.mu.Unlock()
	return c.Conn.Write(b)
}

// firstClientHello runs spec once and returns the CRYPTO frames of the
// client's first Initial, decrypted, in the order the packet carries them.
func firstClientHello(t *testing.T, spec []byte) []cryptoFrame {
	t.Helper()
	s := startServer(t, spec, 1)
	var mu sync.Mutex
	var sent [][]byte
	old := wrapSocket
	wrapSocket = func(c net.Conn) net.Conn { return &capture{Conn: c, mu: &mu, sent: &sent} }
	defer func() { wrapSocket = old }()
	j := job(spec)
	j.CertPEM = s.certPEM
	requireDone(t, runJob(t, j, s)[0], false)
	mu.Lock()
	defer mu.Unlock()
	for _, d := range sent {
		if frames, ok := openInitial(d); ok {
			return frames
		}
	}
	t.Fatal("no client Initial on the wire")
	return nil
}

// sniCut reports whether the SNI is cut: whether no single CRYPTO frame
// carries the whole name.
func sniCut(frames []cryptoFrame) bool {
	for _, f := range frames {
		if bytes.Contains(f.data, []byte(sni)) {
			return false
		}
	}
	return true
}

// Under the harness, quic-go's ClientHello scrambling is off, so the first
// Initial carries the SNI whole, unshaped and under a client_only spec
// that leaves the Initial alone. Without the switch the same run cuts it,
// which shows the check sees a cut.
func TestClientHelloIsNotCut(t *testing.T) {
	for name, spec := range map[string][]byte{
		"unshaped control": []byte(emptySpec),
		"client_only":      builtin(t, "pre-initial-junk"),
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(plainClientHelloEnv, "")
			frames := firstClientHello(t, spec)
			require.True(t, sniCut(frames), "with scrambling on, quic-go cuts the SNI")

			plainClientHello()
			frames = firstClientHello(t, spec)
			require.False(t, sniCut(frames), "the harness's ClientHello must carry the SNI whole")
			require.Zero(t, frames[0].offset, "and in order")
		})
	}
}

// The command, run as glamour-loop is: the server prints its ready line
// once its ports listen and writes the certificate it made, and the client
// pins that certificate and prints one result line per port.
func TestCommand(t *testing.T) {
	dir := t.TempDir()
	spec := filepath.Join(dir, "spec with space.json")
	require.NoError(t, os.WriteFile(spec, []byte(emptySpec), 0o600))
	cert, key, arrivals := filepath.Join(dir, "c.pem"), filepath.Join(dir, "k.pem"), filepath.Join(dir, "arrivals")
	ports := freeUDPPorts(t, 2)
	plist := strings.Join(ports, ",")
	srv := exec.Command(os.Args[0], "server", "--spec", spec, "--listen", "127.0.0.1:0", "--ports", plist,
		"--sni", sni, "--cert", cert, "--cert-key", key, "--arrivals", arrivals)
	srv.Env = append(os.Environ(), "GLAMOUR_EVAL_CHILD=1")
	out, err := srv.StdoutPipe()
	require.NoError(t, err)
	startChild(t, srv)
	lines := make(chan string, 1)
	go func() {
		line, _ := bufio.NewReader(out).ReadString('\n')
		lines <- line
	}()
	select {
	case line := <-lines:
		require.Equal(t, "ready 127.0.0.1:"+ports[0]+",127.0.0.1:"+ports[1], strings.TrimSpace(line))
	case <-time.After(20 * time.Second):
		t.Fatal("no ready line on stdout")
	}
	cli := exec.Command(os.Args[0], "client", "--spec", spec, "--server", "127.0.0.1:"+ports[0], "--ports", plist,
		"--sni", sni, "--cert", cert, "--bytes", "60000", "--late-after", "100ms", "--late-timeout", "5s", "--trace")
	cli.Env = append(os.Environ(), "GLAMOUR_EVAL_CHILD=1")
	stdout, err := cli.Output()
	require.NoError(t, err, string(stdout))
	rs := parseResults(t, string(stdout))
	require.Len(t, rs, 2)
	for i, r := range rs {
		requireDone(t, r, true)
		require.Equal(t, "127.0.0.1:"+ports[i], r.ServerAddr)
		require.Equal(t, 60000, r.BytesSent)
		require.NotEmpty(t, r.Trace)
	}
	logged, err := os.ReadFile(arrivals)
	require.NoError(t, err)
	require.Contains(t, string(logged), `"arrival":"`+rs[0].Trace[0].ID+`"`)

	// The command turns SNI cutting off itself, from an environment
	// without the switch: its first Initial carries the SNI whole.
	relay := startRelay(t, "127.0.0.1:"+ports[0])
	cli = exec.Command(os.Args[0], "client", "--spec", spec, "--server", relay.addr, "--sni", sni, "--cert", cert,
		"--bytes", "50000")
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, plainClientHelloEnv+"=") {
			cli.Env = append(cli.Env, kv)
		}
	}
	cli.Env = append(cli.Env, "GLAMOUR_EVAL_CHILD=1")
	stdout, err = cli.Output()
	require.NoError(t, err, string(stdout))
	requireDone(t, parseResults(t, string(stdout))[0], false)
	frames, ok := openInitial(relay.first())
	require.True(t, ok, "the flow's first datagram is the client's Initial")
	require.False(t, sniCut(frames), "glamour-eval client must send the SNI whole")
}

// relay forwards one client flow to a server and keeps the client's first
// datagram.
type relay struct {
	addr string
	mu   sync.Mutex
	got  []byte
}

func (r *relay) first() []byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.got
}

func startRelay(t *testing.T, server string) *relay {
	t.Helper()
	front, err := net.ListenPacket("udp", "127.0.0.1:0")
	require.NoError(t, err)
	back, err := net.Dial("udp", server)
	require.NoError(t, err)
	t.Cleanup(func() { front.Close(); back.Close() })
	r := &relay{addr: front.LocalAddr().String()}
	var client net.Addr
	var cmu sync.Mutex
	go func() {
		b := make([]byte, 65535)
		for {
			n, from, err := front.ReadFrom(b)
			if err != nil {
				return
			}
			cmu.Lock()
			client = from
			cmu.Unlock()
			r.mu.Lock()
			if r.got == nil {
				r.got = bytes.Clone(b[:n])
			}
			r.mu.Unlock()
			back.Write(b[:n])
		}
	}()
	go func() {
		b := make([]byte, 65535)
		for {
			n, err := back.Read(b)
			if err != nil {
				return
			}
			cmu.Lock()
			to := client
			cmu.Unlock()
			if to != nil {
				front.WriteTo(b[:n], to)
			}
		}
	}()
	return r
}

// freeUDPPorts returns n distinct free ports: it holds each socket until
// all are chosen, or the system could hand out the same port twice.
func freeUDPPorts(t *testing.T, n int) []string {
	t.Helper()
	var ports []string
	for range n {
		pc, err := net.ListenPacket("udp", "127.0.0.1:0")
		require.NoError(t, err)
		defer pc.Close()
		_, port, err := net.SplitHostPort(pc.LocalAddr().String())
		require.NoError(t, err)
		ports = append(ports, port)
	}
	return ports
}

// startChild starts cmd, and kills and reaps it when the test ends. The
// test may call the returned wait itself: the process is waited for once.
func startChild(t *testing.T, cmd *exec.Cmd) (wait func() error) {
	t.Helper()
	require.NoError(t, cmd.Start())
	wait = sync.OnceValue(cmd.Wait)
	t.Cleanup(func() {
		cmd.Process.Kill()
		wait()
	})
	return wait
}

// A link-local server is dialed through the interface its zone names.
func TestLinkLocalServer(t *testing.T) {
	addr := linkLocalAddr(t)
	pc, err := net.ListenUDP("udp", addr)
	require.NoError(t, err)
	prog, err := glamour.CompileJSON([]byte(emptySpec), glamour.CompileOptions{})
	require.NoError(t, err)
	certPEM, keyPEM, err := selfSigned(sni)
	require.NoError(t, err)
	srv, err := Serve(prog, nil, certPEM, keyPEM, pc)
	require.NoError(t, err)
	defer pc.Close()
	defer srv.Close()
	j := job([]byte(emptySpec))
	j.CertPEM = certPEM
	r := j.Run(pc.LocalAddr().(*net.UDPAddr))
	require.Equal(t, StageDone, r.Stage, r.Error)
}

func linkLocalAddr(t *testing.T) *net.UDPAddr {
	t.Helper()
	ifs, err := net.Interfaces()
	require.NoError(t, err)
	for _, i := range ifs {
		addrs, _ := i.Addrs()
		for _, a := range addrs {
			n, ok := a.(*net.IPNet)
			if !ok || n.IP.To4() != nil || !n.IP.IsLinkLocalUnicast() {
				continue
			}
			u := &net.UDPAddr{IP: n.IP, Zone: i.Name}
			if pc, err := net.ListenUDP("udp", u); err == nil {
				pc.Close()
				return u
			}
		}
	}
	t.Skip("no usable IPv6 link-local address")
	return nil
}

// A QUIC v1 client Initial, decrypted (RFC 9001 §5).

type cryptoFrame struct {
	offset uint64
	data   []byte
}

var initialSalt = []byte{0x38, 0x76, 0x2c, 0xf7, 0xf5, 0x59, 0x34, 0xb3, 0x4d, 0x17,
	0x9a, 0xe6, 0xa4, 0xc8, 0x0c, 0xad, 0xcc, 0xbb, 0x7f, 0x0a}

func expandLabel(secret []byte, label string, n int) []byte {
	full := "tls13 " + label
	info := binary.BigEndian.AppendUint16(nil, uint16(n))
	info = append(info, byte(len(full)))
	info = append(info, full...)
	info = append(info, 0)
	out, err := hkdf.Expand(sha256.New, secret, string(info), n)
	if err != nil {
		panic(err)
	}
	return out
}

func varint(b []byte) (uint64, int, bool) {
	if len(b) == 0 {
		return 0, 0, false
	}
	n := 1 << (b[0] >> 6)
	if len(b) < n {
		return 0, 0, false
	}
	v := uint64(b[0] & 0x3f)
	for i := 1; i < n; i++ {
		v = v<<8 | uint64(b[i])
	}
	return v, n, true
}

// openInitial decrypts p if it starts with a QUIC v1 client Initial and
// returns its CRYPTO frames in packet order.
func openInitial(p []byte) ([]cryptoFrame, bool) {
	if len(p) < 7 || p[0]&0xf0 != 0xc0 || binary.BigEndian.Uint32(p[1:5]) != 1 {
		return nil, false
	}
	i := 5
	dcidLen := int(p[i])
	i++
	if len(p) < i+dcidLen+1 {
		return nil, false
	}
	dcid := p[i : i+dcidLen]
	i += dcidLen
	i += 1 + int(p[i])
	tokLen, n, ok := varint(p[i:])
	if !ok {
		return nil, false
	}
	i += n + int(tokLen)
	length, n, ok := varint(p[i:])
	if !ok {
		return nil, false
	}
	i += n
	pnOff := i
	if len(p) < pnOff+int(length) || length < 20 {
		return nil, false
	}
	initial, err := hkdf.Extract(sha256.New, dcid, initialSalt)
	if err != nil {
		return nil, false
	}
	client := expandLabel(initial, "client in", 32)
	key, iv, hp := expandLabel(client, "quic key", 16), expandLabel(client, "quic iv", 12), expandLabel(client, "quic hp", 16)
	hb, err := aes.NewCipher(hp)
	if err != nil {
		return nil, false
	}
	pkt := bytes.Clone(p[:pnOff+int(length)])
	mask := make([]byte, 16)
	hb.Encrypt(mask, pkt[pnOff+4:pnOff+20])
	pkt[0] ^= mask[0] & 0x0f
	pnLen := int(pkt[0]&0x03) + 1
	var pn uint64
	for k := range pnLen {
		pkt[pnOff+k] ^= mask[1+k]
		pn = pn<<8 | uint64(pkt[pnOff+k])
	}
	nonce := bytes.Clone(iv)
	for k := range 8 {
		nonce[11-k] ^= byte(pn >> (8 * k))
	}
	kb, err := aes.NewCipher(key)
	if err != nil {
		return nil, false
	}
	aead, err := cipher.NewGCM(kb)
	if err != nil {
		return nil, false
	}
	hdrEnd := pnOff + pnLen
	pt, err := aead.Open(nil, nonce, pkt[hdrEnd:], pkt[:hdrEnd])
	if err != nil {
		return nil, false
	}
	var frames []cryptoFrame
	for j := 0; j < len(pt); {
		switch t := pt[j]; {
		case t == 0x00 || t == 0x01:
			j++
		case t == 0x06:
			j++
			off, n, ok := varint(pt[j:])
			if !ok {
				return frames, true
			}
			j += n
			l, n, ok := varint(pt[j:])
			if !ok || j+n+int(l) > len(pt) {
				return frames, true
			}
			j += n
			frames = append(frames, cryptoFrame{offset: off, data: pt[j : j+int(l)]})
			j += int(l)
		default:
			// ACK and anything else: the CRYPTO frames before it are enough.
			return frames, len(frames) > 0
		}
	}
	return frames, len(frames) > 0
}
