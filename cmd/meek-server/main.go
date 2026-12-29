// Meek-server serves the meek-v1 protocol over plain HTTP. It answers the
// SOCKS5 CONNECT that opens each session and connects only to public addresses
// other than its host's own.
//
// With -upstream it instead relays each session verbatim to that address,
// whose listener then decides which destinations are reachable; that requires
// -allow-unfiltered-upstream.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/getlantern/lantern-box/protocol/meek"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "meek-server: %v\n", err)
		os.Exit(1)
	}
}

type options struct {
	listen      string
	upstream    string
	path        string
	maxBody     int
	holdoff     time.Duration
	idleTimeout time.Duration
	authToken   string
	debug       bool
}

func parseOptions(args []string) (options, error) {
	var o options
	var allowUnfilteredUpstream bool
	fs := flag.NewFlagSet("meek-server", flag.ContinueOnError)
	fs.StringVar(&o.listen, "listen", "127.0.0.1:8080", "address to listen on")
	fs.StringVar(&o.upstream, "upstream", "", "relay each session verbatim to this TCP address (e.g. a SOCKS5 proxy) instead of dialing destinations in-process; requires -allow-unfiltered-upstream")
	fs.BoolVar(&allowUnfilteredUpstream, "allow-unfiltered-upstream", false, "permit -upstream, whose target decides which destinations clients can reach, including this host and its private networks")
	fs.StringVar(&o.path, "path", "/", "http.ServeMux pattern the server handles; one ending in / also matches every path below it")
	fs.IntVar(&o.maxBody, "max-body", 256*1024, "max request/response body bytes per poll (matches the client's 256 KiB default)")
	fs.DurationVar(&o.holdoff, "holdoff", 50*time.Millisecond, "how long to wait for upstream bytes before responding")
	fs.DurationVar(&o.idleTimeout, "idle-timeout", 5*time.Minute, "session idle reap threshold")
	fs.StringVar(&o.authToken, "auth-token", "", "shared secret required in the X-Meek-Auth header; empty disables the check")
	fs.BoolVar(&o.debug, "debug", false, "verbose logging")
	if err := fs.Parse(args); err != nil {
		return options{}, err
	}
	// Flag parsing stops at the first positional argument, so any flag after
	// one would be silently ignored.
	if fs.NArg() > 0 {
		return options{}, fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}
	// http.Server listens on every interface, port 80, for an empty address.
	if o.listen == "" {
		return options{}, errors.New("-listen must not be empty")
	}
	if o.upstream != "" && !allowUnfilteredUpstream {
		return options{}, errors.New("-upstream relays sessions to a proxy that meek-server cannot filter; " +
			"drop -upstream to dial public destinations in-process, or pass -allow-unfiltered-upstream to accept that")
	}
	if o.upstream == "" && allowUnfilteredUpstream {
		return options{}, errors.New("-allow-unfiltered-upstream is set without -upstream")
	}
	return o, nil
}

func run(args []string) error {
	opts, err := parseOptions(args)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}

	logLevel := slog.LevelInfo
	if opts.debug {
		logLevel = slog.LevelDebug
	}
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: logLevel}))

	if opts.upstream != "" {
		logger.Warn("meek-server: relaying sessions to -upstream without filtering destinations", slog.String("upstream", opts.upstream))
	}

	srv, err := meek.NewServer(meek.ServerConfig{
		Upstream:           opts.upstream,
		MaxBodyBytes:       opts.maxBody,
		ResponseHoldoff:    opts.holdoff,
		SessionIdleTimeout: opts.idleTimeout,
		AuthToken:          opts.authToken,
		Logger:             logger,
	})
	if err != nil {
		return fmt.Errorf("create server: %w", err)
	}
	defer srv.Close()

	mux := http.NewServeMux()
	mux.Handle(opts.path, srv)
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "ok sessions=%d\n", srv.SessionCount())
	})

	httpServer := &http.Server{
		Addr:    opts.listen,
		Handler: mux,
		// Bound slow/abusive clients. Generous vs meek's poll model: each POST
		// sends its body then gets a response within ResponseHoldoff, so these
		// only kill genuinely-stuck connections, not normal polls.
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       60 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		logger.Info("meek-server starting",
			slog.String("listen", opts.listen),
			slog.String("upstream", opts.upstream),
			slog.String("path", opts.path),
		)
		if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)

	select {
	case err := <-errCh:
		if err != nil {
			return fmt.Errorf("listen: %w", err)
		}
	case sig := <-sigCh:
		logger.Info("meek-server shutting down", slog.String("signal", sig.String()))
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = httpServer.Shutdown(ctx)
	}
	return nil
}
