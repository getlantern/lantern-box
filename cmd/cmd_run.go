package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	runtimeDebug "runtime/debug"
	"strings"
	"syscall"
	"time"

	box "github.com/sagernet/sing-box"
	"github.com/sagernet/sing-box/adapter"
	C "github.com/sagernet/sing-box/constant"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-box/option"
	E "github.com/sagernet/sing/common/exceptions"
	"github.com/sagernet/sing/common/json"
	"github.com/spf13/cobra"

	"github.com/getlantern/lantern-box/internal/memtune"
	lbotel "github.com/getlantern/lantern-box/otel"
	"github.com/getlantern/lantern-box/peerrules"
	"github.com/getlantern/lantern-box/protocol/unbounded/exit"
	"github.com/getlantern/lantern-box/tracker/clientcontext"
	"github.com/getlantern/lantern-box/tracker/datacap"
	"github.com/getlantern/lantern-box/tracker/metrics"
)

func init() {
	rootCmd.AddCommand(runCmd)
	runCmd.Flags().String("config", "config.json", "Configuration file path")
	// Only the client's country is looked up, so the default is the Country
	// database: the whole database is held in memory, and City is about
	// eight times larger, which adds up on hosts running one proxy per route.
	// The flag names predate the switch and are kept for compatibility.
	runCmd.Flags().String("geo-city-url", "https://lanterngeo.lantern.io/GeoLite2-Country.mmdb.tar.gz", "URL for downloading the GeoLite2 database used to look up client countries")
	runCmd.Flags().String("city-database-name", "GeoLite2-Country.mmdb", "Name of the database in the tarball, and the filename it is stored under")
	runCmd.Flags().String("geo-isp-url", "https://lanterngeo.lantern.io/GeoIP2-ISP.mmdb.tar.gz", "URL for downloading the GeoIP2-ISP database that tags proxy.io with client.asn and client.isp; empty disables the tags")
	runCmd.Flags().String("isp-database-name", "GeoIP2-ISP.mmdb", "Filename for storing the GeoIP2-ISP database")
	runCmd.Flags().String("datacap-url", "", "Datacap server URL")
	runCmd.Flags().String("proxy-info", "", "Path to proxy info INI file")
	runCmd.Flags().String("memtune-file", "", "JSON file of Go memory settings applied live (default: runtime.json next to the config file)")
	runCmd.Flags().String("admission-file", "", "JSON file of per-client flow limits and memory overload thresholds applied live (default: admission.json next to the config file)")
}

var runCmd = &cobra.Command{
	Use:   "run",
	Short: "Run service",
	RunE: func(cmd *cobra.Command, args []string) error {
		path, err := cmd.Flags().GetString("config")
		if err != nil {
			return fmt.Errorf("get config flag: %w", err)
		}
		datacapURL, err := cmd.Flags().GetString("datacap-url")
		if err != nil {
			return fmt.Errorf("get datacap-url flag: %w", err)
		}
		memtuneFile, err := cmd.Flags().GetString("memtune-file")
		if err != nil {
			return fmt.Errorf("get memtune-file flag: %w", err)
		}
		if memtuneFile == "" {
			memtuneFile = filepath.Join(filepath.Dir(path), "runtime.json")
		}
		admissionFile, err := cmd.Flags().GetString("admission-file")
		if err != nil {
			return fmt.Errorf("get admission-file flag: %w", err)
		}
		return run(path, datacapURL, memtuneFile, admissionFilePath(admissionFile, path))
	},
}

// readConfig reads and parses a config, turning off an Unbounded volunteer's direct exit unless
// the config carries the rules that check strangers' traffic, as node does for lantern-cloud's.
// The box must be built with the context it returns, which the volunteer needs to run the exit.
func readConfig(path string) (context.Context, option.Options, error) {
	content, err := os.ReadFile(path)
	if err != nil {
		return nil, option.Options{}, fmt.Errorf("reading config file: %w", err)
	}
	options, err := json.UnmarshalExtendedContext[option.Options](globalCtx, content)
	if err != nil {
		return nil, option.Options{}, fmt.Errorf("parsing config file: %w", err)
	}
	ctx, stripped := peerrules.CheckDirectExit(globalCtx, &options)
	if stripped {
		log.Warn("the config's rules failed the direct exit check, so its Unbounded volunteer won't exit traffic directly")
	}
	return ctx, options, nil
}

// clientContextBounds reads a client-info frame from every routed connection
// but a volunteer's direct exit streams, which carry a user's own traffic and
// would stall waiting for one.
func clientContextBounds() clientcontext.MatchBounds {
	return clientcontext.MatchBounds{
		Inbound:        []string{""},
		Outbound:       []string{""},
		ExcludeInbound: []string{exit.InboundTag},
	}
}

// trackerRouter is the part of a box's router the trackers are added to.
type trackerRouter interface {
	AppendTracker(tracker adapter.ConnectionTracker)
}

// appendTrackers adds the proxy's connection trackers to router, which wraps
// a routed connection in them in this order. closeTrackers must be called
// after the box is closed, and after ctx is cancelled.
func appendTrackers(ctx context.Context, router trackerRouter, datacapURL string, admissionFile *admissionSource) (closeTrackers func(), err error) {
	clientCtxMgr := clientcontext.NewManager(clientContextBounds(), log.StdLogger())
	// Register Manager before trackers that call clientcontext.InfoFromConn,
	// because it wraps the connection they inspect.
	router.AppendTracker(clientCtxMgr)

	var closers []func()
	closeTrackers = func() {
		for _, c := range closers {
			c()
		}
	}
	if lbotel.Enabled() {
		metricsTracker := metrics.NewTracker(ctx)
		router.AppendTracker(metricsTracker)
		// Adds the bytes its connections counted since its last flush, before
		// main shuts the meter provider down.
		closers = append(closers, func() { _ = metricsTracker.Close() })
		log.Info("Metric Tracking Enabled")
	}

	if datacapURL != "" {
		log.Info("Datacap enabled. Creating tracker...")
		datacapTracker, err := datacap.NewDatacapTracker(
			datacap.Options{
				URL:               datacapURL,
				TrafficCategories: os.Getenv("LANTERN_TRAFFIC_CATEGORIES") == "1",
				LanternHosts:      strings.Split(os.Getenv("LANTERN_TRAFFIC_SERVICE_HOSTS"), ","),
				ProbeHosts:        strings.Split(os.Getenv("LANTERN_TRAFFIC_PROBE_HOSTS"), ","),
				ReportInterval:    "10s",
			},
			log.StdLogger(),
		)
		if err != nil {
			closeTrackers()
			return nil, fmt.Errorf("create datacap tracker: %w", err)
		}
		router.AppendTracker(datacapTracker)
		closers = append(closers, datacapTracker.Close)
	}
	// Last, so its wrapper is the outermost: it is the one the router reports
	// a flow's destination connection to, and when it ends a flow it closes
	// through the wrappers of the trackers before it, which then stop their
	// own waits and record the flow's end.
	admissionCtl := startAdmission(ctx, admissionFile)
	router.AppendTracker(admissionCtl.registry)
	// Its ladder and its file poll stop with ctx, and its registry when it
	// is closed. It closes before the other trackers, which account for the
	// flows it is still closing.
	closers = append([]func(){admissionCtl.Close}, closers...)
	return closeTrackers, nil
}

// create builds and starts a box. closeTrackers must be called after the box
// is closed.
func create(configPath string, datacapURL string, admissionFile *admissionSource) (instance *box.Box, cancel context.CancelFunc, closeTrackers func(), debugOptions *option.DebugOptions, err error) {
	boxCtx, options, err := readConfig(configPath)
	if err != nil {
		return nil, nil, nil, nil, fmt.Errorf("read config: %w", err)
	}
	if options.Experimental != nil {
		debugOptions = options.Experimental.Debug
	}

	ctx, cancel := context.WithCancel(boxCtx)
	instance, err = box.New(box.Options{
		Context: ctx,
		Options: options,
	})
	if err != nil {
		cancel()
		return nil, nil, nil, debugOptions, fmt.Errorf("create service: %w", err)
	}

	closeTrackers, err = appendTrackers(ctx, instance.Router(), datacapURL, admissionFile)
	if err != nil {
		cancel()
		return nil, nil, nil, debugOptions, err
	}

	osSignals := make(chan os.Signal, 1)
	signal.Notify(osSignals, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer func() {
		signal.Stop(osSignals)
		close(osSignals)
	}()
	startCtx, finishStart := context.WithCancel(context.Background())
	go func() {
		_, loaded := <-osSignals
		if loaded {
			cancel()
			closeMonitor(startCtx)
		}
	}()
	err = instance.Start()
	finishStart()
	if err != nil {
		cancel()
		closeTrackers()
		return nil, nil, nil, debugOptions, E.Cause(err, "start service")
	}
	return instance, cancel, closeTrackers, debugOptions, nil
}

func closeMonitor(ctx context.Context) {
	time.Sleep(C.FatalStopTimeout)
	select {
	case <-ctx.Done():
		return
	default:
	}
	log.Fatal("sing-box did not close!")
}

func run(configPath string, datacapURL string, memtuneFile string, admissionPath string) error {
	log.Info("build info: version ", version, ", commit ", commit)
	osSignals := make(chan os.Signal, 1)
	signal.Notify(osSignals, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(osSignals)
	tuner := memtune.New(memtuneFile, memtune.DefaultInterval)
	tunerCtx, stopTuner := context.WithCancel(context.Background())
	defer stopTuner()
	tunerStarted := false
	// One for every box this process runs: a box started by a reload keeps
	// the settings in force if the file has become invalid.
	admissionFile := newAdmissionSource(admissionPath)
	for {
		instance, cancel, closeTrackers, debugOptions, err := create(configPath, datacapURL, admissionFile)
		// Building the box applied the new config's debug options, even if
		// it then failed to start.
		tuner.Resync(debugOptions)
		if err != nil {
			return err
		}
		if !tunerStarted {
			go tuner.Run(tunerCtx)
			tunerStarted = true
		}
		runtimeDebug.FreeOSMemory()
		for {
			osSignal := <-osSignals
			log.Info("received signal: ", osSignal)
			if osSignal == syscall.SIGHUP {
				err = check(configPath)
				// check builds a box from the new config, which applies its
				// debug options; put the running config's back.
				tuner.Resync(debugOptions)
				if err != nil {
					log.Error(E.Cause(err, "reload service"))
					continue
				}
			}
			cancel()
			closeCtx, closed := context.WithCancel(context.Background())
			go closeMonitor(closeCtx)
			err = instance.Close()
			closed()
			// After the box has closed its connections, so their last bytes
			// are reported. Not everything in it has a deadline: the
			// datacap reporter's final flush has a budget of five seconds
			// and the flow registry gives its closes five, but the metrics
			// tracker's last flush takes as long as it takes, and nothing
			// watches over the whole.
			closeTrackers()
			if osSignal != syscall.SIGHUP {
				if err != nil {
					log.Error(E.Cause(err, "sing-box did not closed properly"))
				}
				return nil
			}
			break
		}
	}
}
