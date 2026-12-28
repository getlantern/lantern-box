// Command loadgen reproduces proxy overload: run opens many proxied flows
// from simulated devices through real lantern-box outbounds, and sink is the
// destination those flows connect to.
package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	M "github.com/sagernet/sing/common/metadata"
	"github.com/spf13/cobra"
)

const rootHelp = `loadgen drives a lantern-box proxy with many flows per simulated device and
measures what a well-behaved client on the same proxy experiences.

Build tags: -tags with_quic,with_utls is the smallest set that builds every
supported outbound. with_quic is needed by hysteria2 and hysteria2x, with_utls
by vless+reality; shadowsocks and trojan need neither. The release set
(with_gvisor,with_quic,with_dhcp,with_wireguard,with_utls,with_acme,with_clash_api)
works too.

Both subcommands raise RLIMIT_NOFILE to the hard limit at start. One source
address reaches one destination address over at most the local ephemeral port
range, about 28,000 TCP flows with Linux defaults
(net.ipv4.ip_local_port_range): that bounds the generator's flows to one
proxy, and the proxy's flows to one sink port (see run --target).`

const sinkHelp = `sink is the destination for generated flows. Each listener has one mode:

  hold     read and discard, never write
  discard  the same as hold
  echo     write back what was read
  source   read and discard, and write at --rate-bps per connection
  stall    accept and never read, so an upload backs up into the proxy
  slow     read at --read-bps per connection, never write

--rate-bps and --read-bps are bits per second, in multiples of 8.

--listen and --udp-listen may be repeated, each as ADDR or ADDR=MODE; a bare
ADDR takes --mode. A UDP listener echoes datagrams in echo mode and drops them
in every other mode.

A stall or slow connection is closed once the sink sees that its peer has
closed or reset it, checked every second without reading. A peer that still
has unsent data queued cannot deliver its close past a full receive window, so
such a connection stays open until the peer's kernel gives up and resets it.
Seeing a close without reading needs Linux or macOS. Elsewhere stall is
refused, and a slow connection learns of its peer's close only once it has
read everything queued before it.

Every second sink prints one line with, per listener, the open connections
and the bytes read and written in that second.`

const runHelp = `run opens --flows-per-device TCP flows and --udp-flows-per-device UDP flows
from each of --devices simulated devices over --ramp, holds them for --hold,
then closes them. A flow that fails or is closed by the proxy is counted and
not reopened.

--outbound is one sing-box outbound object (a track's client options with
"server" filled in): shadowsocks, hysteria2, hysteria2x, vless (with reality)
or trojan. Each device gets its own outbound instance, so on QUIC protocols one
device is one QUIC connection.

Devices are PREFIX-1..N. Without --device-prefix the prefix is lg- and six
random hex digits, new for every run, so that a device ID a datacap sidecar
capped in an earlier run does not throttle this one. A --device-prefix is used
as given. Each device sends its own client-info frame at the start of every
flow, as a Lantern client does. With --identified=false no frame is sent, as
from a stock client. The canary keeps its own identity unless
--canary-identified=false, and late devices always send theirs.

--ramp-order flows (default) starts the flows linearly over the ramp, one on
every device per round, so every device is connected almost from the start.
--ramp-order devices starts device k's flows all at once at k/N of the ramp,
so devices with no open flow keep arriving for the whole ramp.

--target may be repeated: a device's TCP flows go round-robin over the
targets, which spreads the proxy's connections over several sink ports.

TCP flows send one byte when they open. After that a flow
  - sends one byte every 10s (default), or
  - sends its share of --upload-bytes-per-sec, which is per device and split
    evenly over the device's TCP flows, in whole bytes: the first flows send
    one more than the rest when it does not divide, and it must be at least
    one byte per flow. A flow whose upload the destination does not read (a
    stall or slow sink) stays blocked in its write.
    --bytes-per-sec is the older name of the same flag.
Independently of what it sends, a flow reads whatever comes back as fast as it
arrives, or with --slow-read at 1 KiB/s, which fills the buffers on the way
when the target is a source sink.
UDP flows send one 64-byte datagram every 5s to --udp-target, each from its own
association. An open UDP flow is a local association whose first datagram was
written, not a delivery: a proxy that refuses or drops a UDP association can
do so without a word, and the flow then stays in open and open_udp and is in
neither closed_by_peer_total nor refused_total. To see whether datagrams get
through, run UDP flows alone against an echo --udp-target: every 64 bytes of
bytes_up should come back in bytes_down.

--canary adds the device PREFIX-canary with 4 TCP flows to --canary-target
(default: the first --target), which must be an echo sink. Each flow sends a
64-byte message every 250ms. A message is ok when its echo returns and failed
when the flow is down or drops it; a flow that returns no echo for 3s is
closed and redialed after 1s, while one that echoes slowly is kept, however
many messages it is behind. With --canary-before the canary runs alone for
that long before the ramp, and with --canary-after it keeps running that long
after the load's flows are closed.

--late-devices adds N devices PREFIX-late-1..N that start --late-at after the
ramp began: newcomers to a proxy that is already loaded. Each runs 4 echo
flows to --canary-target exactly as the canary does, until the run ends.
They start only while the load is up: --late-at must be less than --ramp plus
--hold, and if the load ends before it anyway (the ramp is over when its last
flow has started, and a run can be interrupted) they are skipped.

The report is JSON lines, to stdout or to the file --report names, which run
creates: a --report file that exists is refused. A run that cannot start
creates none, and a run whose report cannot be written stops and fails.

A run goes through these phases:
  before   the canary alone, for --canary-before
  ramp     the load's flows open
  hold     the load's flows are held
  closing  the generator closes the load's flows and waits, for up to 10s,
           until every one is closed
  after    the canary and the late devices run on without the load, for
           --canary-after. Skipped if the load did not close in time
  close    the canary and the late devices are closed

Every line but the last has type "interval". There is one per --interval, and
at each change of phase one or two for what is left of the phase that ends.
The last of them is of the close phase. A run that is interrupted, or that
cannot write its report, skips the phases it has not reached, which are then
in no line: it goes on to closing only if it has started the load, and then
to close. An interval line has t (RFC 3339 UTC), elapsed_s (since the run
started) and phase, the phase the line is of, and three kinds of counts.
As they are when the line is drawn up, which at a change of phase is before
the next phase starts or stops anything:
  open (TCP and UDP flows open now), open_udp.
Totals since the run started, over all its phases, not to be summed over
lines:
  opened_total,
  failed_total: flows that never opened,
  closed_by_peer_total: flows that opened and then ended before the generator
  closed them,
  closed_early_total: those ended within 2s of opening. That is a refusal, or
  an eviction or shed of a young flow: a per-device cap evicts flows this
  young whenever a device opens more flows than its cap in 2s,
  refused_total: those ended within --refused-within (200ms) of opening and
  before any byte came back. A refused TCP flow looks like this on every
  protocol: the proxy accepts the flow and closes it in the time of one round
  trip plus its connect to the target. A refused UDP flow is counted only if
  the transport reports the close; one that is dropped silently stays open
  (see UDP flows above). It cannot be told from an eviction or shed that
  lands within the same window (a device opening more flows than its cap in
  200ms), nor from a proxy that could not reach the target. A refusal that
  takes longer than the window is counted only in closed_early_total: raise
  --refused-within on a slow path. The "no byte came back" part only helps
  against an echo or source target, where a young evicted flow has usually
  received data and a refused one never has,
  bytes_up_total, bytes_down_total (payload, canary and late devices
  excluded).
Counted since the line before, all of it in the line's phase:
  bytes_up and bytes_down (payload, canary and late devices excluded),
  canary_ok, canary_fail, canary_reconnects,
  canary_rtt_ms_p50 and canary_rtt_ms_max (null when no echo returned),
  and the same five as late_*: the counts summed over the late devices, the
  round trip times over the echoes of all of them together.
The last line has type "summary" and no phase: device_prefix, targets,
ramp_order, the totals, load_start_s (when the ramp began, on the elapsed_s
axis), peak_open,
time_to_peak_s (from the load's start), open_at_end, first_failure_s and
first_failure_t (on the elapsed_s axis; null if nothing failed),
first_open_error and first_close_error (the error of the first flow that
failed to open and of the first one the peer closed), the canary's totals and
canary_phases (ok, fail, reconnects, rtt_ms_p50 and rtt_ms_max for each of
before, ramp, hold, closing and after, by when the echo returned or failed),
and late_devices: per device its id, started_s, first_echo_s (from its start
to its first echo; null if none returned), ok, fail, reconnects and round
trips, with late_connected (devices that got an echo), late_*_total and
late_skipped (the load ended before --late-at, so none started) beside it.
shutdown_timed_out is set, and the command fails, if the load's flows, or at
the end the canary and the late devices, were still closing 10s after the
generator closed them.
A one-line status per interval goes to stderr.`

// fileLimit is RLIMIT_NOFILE after raising it, or 0 if unknown.
var fileLimit uint64

func main() {
	root := &cobra.Command{
		Use:               "loadgen",
		Short:             "Load generator and sink for lantern-box overload tests",
		Long:              rootHelp,
		SilenceErrors:     true,
		SilenceUsage:      true,
		CompletionOptions: cobra.CompletionOptions{DisableDefaultCmd: true},
		PersistentPreRun: func(*cobra.Command, []string) {
			var err error
			if fileLimit, err = raiseFileLimit(); err != nil {
				fmt.Fprintln(os.Stderr, "loadgen: raising RLIMIT_NOFILE:", err)
			} else if fileLimit > 0 {
				fmt.Fprintln(os.Stderr, "loadgen: RLIMIT_NOFILE", fileLimit)
			}
		},
	}
	root.AddCommand(newSinkCmd(), newRunCmd())
	if err := root.Execute(); err != nil {
		fmt.Fprintln(os.Stderr, "loadgen:", err)
		os.Exit(1)
	}
}

func signalContext() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
}

func newSinkCmd() *cobra.Command {
	var (
		listen, udpListen []string
		mode              string
		rateBPS, readBPS  int64
	)
	cmd := &cobra.Command{
		Use:   "sink",
		Short: "Accept generated flows",
		Long:  sinkHelp,
		Args:  cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			tcp, err := parseListeners(listen, mode)
			if err != nil {
				return fmt.Errorf("--listen: %w", err)
			}
			udp, err := parseListeners(udpListen, mode)
			if err != nil {
				return fmt.Errorf("--udp-listen: %w", err)
			}
			if len(tcp)+len(udp) == 0 {
				return errors.New("no --listen or --udp-listen address")
			}
			if rateBPS < 0 || readBPS < 0 {
				return errors.New("--rate-bps and --read-bps must not be negative")
			}
			// A connection is paced in whole bytes per second, and a rate
			// below one byte would be 0, which for a source means no limit.
			if rateBPS%8 != 0 || readBPS%8 != 0 {
				return errors.New("--rate-bps and --read-bps must be a multiple of 8")
			}
			s, err := startSink(sinkConfig{tcp: tcp, udp: udp, rateBytesPerSec: rateBPS / 8, readBytesPerSec: readBPS / 8})
			if err != nil {
				return err
			}
			defer s.Close()
			ctx, stop := signalContext()
			defer stop()
			s.printStats(ctx, os.Stdout, time.Second)
			return nil
		},
	}
	flags := cmd.Flags()
	flags.StringArrayVar(&listen, "listen", nil, "TCP listen address, as ADDR or ADDR=MODE; repeatable")
	flags.StringArrayVar(&udpListen, "udp-listen", nil, "UDP listen address, as ADDR or ADDR=MODE; repeatable")
	flags.StringVar(&mode, "mode", string(modeHold), "mode of listeners given without one: hold, echo, discard, source, stall or slow")
	flags.Int64Var(&rateBPS, "rate-bps", 0, "source mode: bits per second written to each connection, a multiple of 8; 0 writes as fast as the connection takes")
	flags.Int64Var(&readBPS, "read-bps", 0, "slow mode: bits per second read from each connection, a multiple of 8")
	return cmd
}

// parseListeners parses ADDR and ADDR=MODE specs. A bare ADDR takes
// defaultMode.
func parseListeners(specs []string, defaultMode string) ([]listenSpec, error) {
	out := make([]listenSpec, 0, len(specs))
	for _, spec := range specs {
		addr, mode, found := strings.Cut(spec, "=")
		if !found {
			mode = defaultMode
		}
		m, err := parseMode(mode)
		if err != nil {
			return nil, fmt.Errorf("%q: %w", spec, err)
		}
		if addr == "" {
			return nil, fmt.Errorf("%q: no address", spec)
		}
		out = append(out, listenSpec{addr: addr, mode: m})
	}
	return out, nil
}

// randomPrefix returns lg- and six random hex digits.
func randomPrefix() string {
	var b [3]byte
	// rand.Read never fails.
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("lg-%x", b)
}

func newRunCmd() *cobra.Command {
	var (
		cfg                      runConfig
		outboundFile, reportFile string
		targets                  []string
		udpTarget, canaryTarget  string
		oldBytesPerSec           int64
	)
	cmd := &cobra.Command{
		Use:   "run",
		Short: "Open flows through a proxy and report what happens to them",
		Long:  runHelp,
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			var err error
			if cfg.outbound, err = os.ReadFile(outboundFile); err != nil {
				return fmt.Errorf("--outbound: %w", err)
			}
			for _, target := range targets {
				addr, err := parseTarget("--target", target)
				if err != nil {
					return err
				}
				cfg.targets = append(cfg.targets, addr)
			}
			if udpTarget != "" {
				if cfg.udpTarget, err = parseTarget("--udp-target", udpTarget); err != nil {
					return err
				}
			}
			if canaryTarget == "" && len(targets) > 0 {
				canaryTarget = targets[0]
			}
			if canaryTarget != "" {
				if cfg.canaryTarget, err = parseTarget("--canary-target", canaryTarget); err != nil {
					return err
				}
			}
			if flags := cmd.Flags(); flags.Changed("bytes-per-sec") {
				if flags.Changed("upload-bytes-per-sec") && oldBytesPerSec != cfg.uploadBytesPerSec {
					return errors.New("--bytes-per-sec and --upload-bytes-per-sec are the same flag and disagree")
				}
				cfg.uploadBytesPerSec = oldBytesPerSec
			}
			if !cmd.Flags().Changed("device-prefix") {
				cfg.devicePrefix = randomPrefix()
			}
			cfg.status = os.Stderr
			// Before the report file is created: a run that cannot start
			// must not leave one behind.
			prepared, err := prepareLoad(cfg)
			if err != nil {
				return err
			}
			report, closeReport, err := openReport(reportFile)
			if err != nil {
				prepared.Close()
				return err
			}
			fmt.Fprintln(os.Stderr, "loadgen: device prefix", cfg.devicePrefix)
			if flows := cfg.devices * (cfg.flowsPerDevice + cfg.udpFlowsPerDevice); fileLimit > 0 && uint64(flows) > fileLimit {
				fmt.Fprintf(os.Stderr, "loadgen: %d flows exceed RLIMIT_NOFILE %d: flows that need a socket each will fail to open past it\n", flows, fileLimit)
			}
			ctx, stop := signalContext()
			defer stop()
			_, err = prepared.run(ctx, report)
			if closeErr := closeReport(); err == nil && closeErr != nil {
				err = fmt.Errorf("writing report: %w", closeErr)
			}
			return err
		},
	}
	flags := cmd.Flags()
	flags.StringVar(&outboundFile, "outbound", "", "file holding one sing-box outbound JSON object")
	flags.StringArrayVar(&targets, "target", nil, "HOST:PORT the TCP flows connect to through the proxy; repeatable, flows go round-robin")
	flags.StringVar(&udpTarget, "udp-target", "", "HOST:PORT the UDP flows send to through the proxy")
	flags.IntVar(&cfg.devices, "devices", 1, "simulated devices")
	flags.IntVar(&cfg.flowsPerDevice, "flows-per-device", 1, "TCP flows per device")
	flags.IntVar(&cfg.udpFlowsPerDevice, "udp-flows-per-device", 0, "UDP flows per device")
	flags.DurationVar(&cfg.ramp, "ramp", 10*time.Second, "time over which the flows open")
	flags.StringVar(&cfg.rampOrder, "ramp-order", rampByFlows, "flows: all devices from the start, flows linearly; devices: one device after another, each with all its flows at once")
	flags.DurationVar(&cfg.hold, "hold", time.Minute, "time the flows stay open after the ramp")
	flags.Int64Var(&cfg.uploadBytesPerSec, "upload-bytes-per-sec", 0, "bytes per second each device sends, split evenly over its TCP flows, at least one byte each; 0 sends one byte per flow every 10s")
	flags.Int64Var(&oldBytesPerSec, "bytes-per-sec", 0, "older name of --upload-bytes-per-sec")
	flags.BoolVar(&cfg.slowRead, "slow-read", false, "read each TCP flow at 1 KiB/s")
	flags.DurationVar(&cfg.refusedWithin, "refused-within", 200*time.Millisecond, "a flow the peer closes this soon after opening, before any byte came back, counts in refused_total")
	flags.BoolVar(&cfg.identified, "identified", true, "send a client-info frame at the start of every flow")
	flags.StringVar(&cfg.platform, "platform", "android", "client-info platform")
	flags.StringVar(&cfg.version, "version", "11.0.1", "client-info version")
	flags.StringVar(&cfg.country, "country", "AE", "client-info country code")
	flags.StringVar(&cfg.devicePrefix, "device-prefix", "", "device IDs are PREFIX-1..N, PREFIX-canary and PREFIX-late-1..N (default: lg- and six random hex digits)")
	flags.BoolVar(&cfg.canary, "canary", false, "add a well-behaved device that measures echo round trips")
	flags.StringVar(&canaryTarget, "canary-target", "", "HOST:PORT of an echo sink for the canary and the late devices (default: the first --target)")
	flags.BoolVar(&cfg.canaryIdentified, "canary-identified", true, "send the canary's client-info frame on its flows")
	flags.DurationVar(&cfg.canaryBefore, "canary-before", 0, "time the canary runs before the ramp starts")
	flags.DurationVar(&cfg.canaryAfter, "canary-after", 0, "time the canary and the late devices keep running after the load's flows are closed")
	flags.IntVar(&cfg.lateDevices, "late-devices", 0, "extra identified devices that start during the load, each with 4 echo flows like the canary")
	flags.DurationVar(&cfg.lateAt, "late-at", 0, "time after the ramp began at which the late devices start")
	flags.StringVar(&reportFile, "report", "", "file the JSON lines report is written to (default: stdout)")
	flags.DurationVar(&cfg.interval, "interval", time.Second, "time between report lines")
	flags.DurationVar(&cfg.dialTimeout, "dial-timeout", 15*time.Second, "time a flow has to connect and send its first byte")
	flags.StringVar(&cfg.logLevel, "log-level", "error", "sing-box log level written to stderr, or off")
	cmd.MarkFlagRequired("outbound")
	return cmd
}

// openReport returns the writer for the report at path, which is stdout for
// "" and "-", and the function that closes it. It creates the file and
// never writes to one that exists.
func openReport(path string) (io.Writer, func() error, error) {
	if path == "" || path == "-" {
		return os.Stdout, func() error { return nil }, nil
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o666)
	if errors.Is(err, fs.ErrExist) {
		return nil, nil, fmt.Errorf("--report %s: report file exists; remove it or choose another name", path)
	}
	if err != nil {
		return nil, nil, fmt.Errorf("--report: %w", err)
	}
	return f, f.Close, nil
}

// parseTarget parses HOST:PORT. It checks the port itself: the address
// parser wraps one outside 1 to 65535 into that range.
func parseTarget(flag, value string) (M.Socksaddr, error) {
	host, portText, err := net.SplitHostPort(value)
	if err != nil || host == "" {
		return M.Socksaddr{}, fmt.Errorf("%s: %q is not HOST:PORT", flag, value)
	}
	port, err := strconv.ParseUint(portText, 10, 16)
	if err != nil || port == 0 {
		return M.Socksaddr{}, fmt.Errorf("%s: %q: the port must be a number from 1 to 65535", flag, value)
	}
	return M.ParseSocksaddrHostPort(host, uint16(port)), nil
}
