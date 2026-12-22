//go:build with_quic

// Command glamour-eval is the evaluation harness of glamour's strategy
// search (glamour DESIGN §19.4, G4b2). It runs only on Lantern's test
// VPSes, driven over SSH by circumvolve's coordinator, never on a user's
// device. It keeps glamour-loop's job and result contract, flags, result
// lines, ready line and arrival log, on lantern-box's production stack: the
// client dials through the hysteria2x outbound with the spec as its
// shaping, and the server is a stock hysteria2 inbound with an echo service
// behind it.
//
//	glamour-eval loopback --spec spec.json [--bytes N] [--sni NAME] [--key B64]
//	glamour-eval server   --spec spec.json --listen ADDR [--ports P,P,...] --sni NAME
//	                      --cert FILE --cert-key FILE [--arrivals FILE] [--key B64]
//	glamour-eval client   --spec spec.json --server ADDR [--ports P,P,...] [--bytes N] [--runs K]
//	                      --sni NAME --cert FILE [--key B64]
//	                      [--timeout D] [--late-after D --late-timeout D] [--trace] [--probe]
//
// The server presents a certificate for --sni, a name the country blocks,
// from --cert and --cert-key; when neither file exists it makes a
// self-signed one and writes both. It refuses a reused certificate that
// isn't for --sni or has expired. The client sends --sni and pins the
// public key of the certificate in its own --cert: only a server with that
// key passes, and the certificate's name and dates aren't checked. --key is
// the spec's key, base64; it defaults to glamour-loop's fixed harness
// secret.
//
// With --ports, the server listens on each of the ports at --listen's host,
// and the client makes one run to each, in order, in place of --runs runs
// to --server's port. With --late-after, each run that completes its
// transfer waits that long and then makes one last exchange on the same
// connection. --trace adds to each run's result a timestamped record of
// every datagram the client sent, each named by a digest of its bytes, and
// --probe (which implies --trace) sends numbered probe datagrams on the
// run's socket after its first datagram, every 250 ms for 10 s. The
// server's --arrivals appends one JSON line per datagram it receives, with
// the same digest, drops the probes, and prints an "arrivals-error" line
// on stdout if a line can't be written.
//
// Each run prints one JSON Result line on stdout.
package main

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"time"

	"github.com/getlantern/glamour"
	qtls "github.com/sagernet/sing-quic"
)

// harnessSecret is glamour-loop's fixed key, the default --key, so a spec
// keyed under glamour-loop runs unchanged.
var harnessSecret = []byte("circumvolve quic-glamour harness secret")

func main() {
	plainClientHello()
	ignoreSIGPIPE()
	if len(os.Args) < 2 {
		usage()
	}
	fs := flag.NewFlagSet(os.Args[1], flag.ExitOnError)
	spec := fs.String("spec", "", "spec JSON path")
	sni := fs.String("sni", "blocked.example", "the name the client sends and the server's certificate is for")
	n := fs.Int("bytes", 64<<10, "bytes to echo, 50–100 KB per §17.7")
	listen := fs.String("listen", "0.0.0.0:4433", "server: address to listen on")
	server := fs.String("server", "", "client: server address")
	runs := fs.Int("runs", 1, "client: runs, each on a fresh socket")
	portList := fs.String("ports", "", "server: ports to listen on; client: one run to each, in place of --runs")
	timeout := fs.Duration("timeout", 20*time.Second, "per run, before the late exchange")
	lateAfter := fs.Duration("late-after", 0, "client: wait this long after the transfer, then make a late exchange")
	lateTimeout := fs.Duration("late-timeout", 5*time.Second, "client: how long the late exchange may take")
	traced := fs.Bool("trace", false, "client: record every datagram sent in each run's result")
	probe := fs.Bool("probe", false, "client: send numbered probes after the first datagram (implies --trace)")
	arrivalsPath := fs.String("arrivals", "", "server: append a JSON line per datagram received to this file")
	certPath := fs.String("cert", "", "server: its certificate, made if missing; client: the certificate whose public key to pin")
	keyPath := fs.String("cert-key", "", "server: its certificate's key, made with --cert if missing")
	key64 := fs.String("key", base64.StdEncoding.EncodeToString(harnessSecret), "the spec's key, base64")
	fs.Parse(os.Args[2:])
	if *spec == "" {
		usage()
	}
	if err := checkBytes(*n); err != nil {
		exit(2, err)
	}
	if err := checkTimeouts(*timeout, Late{After: *lateAfter, Timeout: *lateTimeout}); err != nil {
		exit(2, err)
	}
	ports, err := parsePorts(*portList)
	if err != nil {
		exit(2, err)
	}
	key, err := base64.StdEncoding.DecodeString(*key64)
	if err != nil {
		exit(2, fmt.Errorf("--key is not valid base64"))
	}
	b, err := os.ReadFile(*spec)
	if err != nil {
		exit(1, err)
	}
	job := Job{Spec: b, Key: key, SNI: *sni, Bytes: *n, Timeout: *timeout,
		Late: Late{After: *lateAfter, Timeout: *lateTimeout}, Trace: Trace{On: *traced || *probe, Probe: *probe}}
	switch os.Args[1] {
	case "loopback":
		r := Loopback(job)
		if err := printResult(os.Stdout, r); err != nil {
			exit(outputFailed, err)
		}
		if r.Stage != StageDone {
			os.Exit(1)
		}
	case "server":
		prog, err := glamour.CompileJSON(b, glamour.CompileOptions{})
		if err != nil {
			if err := printResult(os.Stdout, Result{Stage: StageCompile, Error: err.Error()}); err != nil {
				exit(outputFailed, err)
			}
			os.Exit(1)
		}
		certPEM, keyPEM, err := serverCert(*certPath, *keyPath, *sni)
		if err != nil {
			exit(1, err)
		}
		addrs := []string{*listen}
		if len(ports) > 0 {
			host, _, err := net.SplitHostPort(*listen)
			if err != nil {
				exit(1, err)
			}
			addrs = addrs[:0]
			for _, p := range ports {
				addrs = append(addrs, net.JoinHostPort(host, strconv.Itoa(p)))
			}
		}
		var log *ArrivalLog
		if *arrivalsPath != "" {
			f, err := os.OpenFile(*arrivalsPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
			if err != nil {
				exit(1, err)
			}
			log = newArrivalLog(f, os.Stdout)
		}
		var bound []string
		for _, a := range addrs {
			pc, err := listenUDP(a)
			if err != nil {
				exit(1, err)
			}
			var wrapped net.PacketConn = pc
			if log != nil {
				wrapped = log.Wrap(pc)
			}
			if _, err := Serve(prog, key, certPEM, keyPEM, wrapped); err != nil {
				if err := printResult(os.Stdout, Result{Stage: stageOf(err, StageListen), Error: err.Error()}); err != nil {
					exit(outputFailed, err)
				}
				exit(1, err)
			}
			bound = append(bound, pc.LocalAddr().String())
		}
		if _, err := fmt.Println(readyLine(bound)); err != nil {
			exit(outputFailed, err)
		}
		var lost <-chan error // nil, which never receives, without a log
		if log != nil {
			lost = log.Lost()
		}
		exit(outputFailed, <-lost)
	case "client":
		if *certPath == "" {
			exit(2, fmt.Errorf("the client needs --cert, the server's certificate to pin"))
		}
		certPEM, err := os.ReadFile(*certPath)
		if err != nil {
			exit(1, err)
		}
		if _, err := parseCert(certPEM); err != nil {
			exit(2, fmt.Errorf("--cert %s: %w", *certPath, err))
		}
		job.CertPEM = certPEM
		addr, err := net.ResolveUDPAddr("udp", *server)
		if err != nil {
			exit(1, err)
		}
		if len(ports) == 0 && *runs < 1 {
			exit(2, fmt.Errorf("--runs must be at least 1"))
		}
		ok, err := runClient(job, targets(addr, ports, *runs), os.Stdout)
		if err != nil {
			exit(outputFailed, fmt.Errorf("writing results: %w", err))
		}
		if !ok {
			os.Exit(1)
		}
	default:
		usage()
	}
}

// listenUDP listens on addr, with the socket's buffers sized as sing-box's
// listener sizes a hysteria2 inbound's: the arrival log hides the socket
// from quic-go, which would size them itself.
func listenUDP(addr string) (*net.UDPConn, error) {
	ua, err := net.ResolveUDPAddr("udp", addr)
	if err != nil {
		return nil, err
	}
	pc, err := net.ListenUDP("udp", ua)
	if err != nil {
		return nil, err
	}
	qtls.SetDesiredBufferSizes(pc)
	return pc, nil
}

// Loopback runs one transfer to a server on 127.0.0.1 in this process,
// with a certificate made for the job's SNI.
func Loopback(j Job) Result {
	if err := checkBytes(j.Bytes); err != nil {
		return Result{Stage: StageArgs, Error: err.Error()}
	}
	if err := checkTimeouts(j.Timeout, j.Late); err != nil {
		return Result{Stage: StageArgs, Error: err.Error()}
	}
	certPEM, keyPEM, err := selfSigned(j.SNI)
	if err != nil {
		return Result{Stage: StageListen, Error: err.Error()}
	}
	j.CertPEM = certPEM
	if err := j.Check(); err != nil {
		return Result{Stage: StageCompile, Error: err.Error()}
	}
	prog, err := glamour.CompileJSON(j.Spec, glamour.CompileOptions{})
	if err != nil {
		return Result{Stage: StageCompile, Error: err.Error()}
	}
	pc, err := listenUDP("127.0.0.1:0")
	if err != nil {
		return Result{Stage: StageListen, Error: err.Error()}
	}
	// The service doesn't close a socket it was handed, so pc is closed
	// here, after it.
	defer pc.Close()
	srv, err := Serve(prog, j.Key, certPEM, keyPEM, pc)
	if err != nil {
		return Result{Stage: stageOf(err, StageListen), Error: err.Error()}
	}
	defer srv.Close()
	return j.Run(pc.LocalAddr().(*net.UDPAddr))
}

func printResult(w io.Writer, r Result) error { return json.NewEncoder(w).Encode(r) }

// outputFailed is the exit code when stdout can't take a line: the results
// are incomplete, which neither 0 nor a failed run's 1 says.
const outputFailed = 3

// stageOf is the stage err names, or def.
func stageOf(err error, def string) string {
	var se *StageError
	if errors.As(err, &se) {
		return se.Stage
	}
	return def
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: glamour-eval loopback|server|client --spec spec.json [flags]")
	os.Exit(2)
}

func exit(code int, err error) {
	fmt.Fprintln(os.Stderr, "glamour-eval:", err)
	os.Exit(code)
}
