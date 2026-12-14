// Package probe dials an outbound and completes one HTTP request through it,
// timed.
package probe

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"regexp"
	"sync"
	"time"

	A "github.com/sagernet/sing-box/adapter"
	M "github.com/sagernet/sing/common/metadata"
	"github.com/sagernet/sing/common/ntp"

	lAdapter "github.com/getlantern/lantern-box/adapter"
)

// ErrUnusableInput wraps a failure caused by Run's own arguments: an unusable
// probeURL, or a non-positive timeout. It means the arguments cannot produce a
// probe, not that the outbound or the target failed.
var ErrUnusableInput = errors.New("unusable probe input")

// Run dials out, completes an HTTP GET to probeURL over that one connection,
// discarding the body, and reports how long it took. A request that completes
// is a success whatever status it returned; when probeURL's handler confirms
// receipt, success also means the handler was reached. The connection is closed
// before Run returns.
//
// The reported duration runs from the moment the request has been written to
// the conn to the end of the response body. The dial, any proxy or TLS
// handshake, and a handshake the outbound defers to the first write are
// excluded. For an outbound that sends the request before its server has
// connected to the target, that connect falls inside the timed window.
//
// out's DialContext must return once ctx is cancelled or its deadline passes;
// Run returns no sooner than that dial does.
func Run(ctx context.Context, out A.Outbound, probeURL string, timeout time.Duration) (time.Duration, error) {
	destination, err := probeDestination(probeURL)
	if err != nil {
		return 0, err
	}
	if timeout <= 0 {
		return 0, fmt.Errorf("%w: non-positive timeout %s", ErrUnusableInput, timeout)
	}

	probeCtx, cancel := context.WithTimeout(lAdapter.ContextWithProbe(ctx), timeout)
	defer cancel()

	conn, err := out.DialContext(probeCtx, "tcp", destination)
	if err != nil {
		return 0, fmt.Errorf("dial: %w", err)
	}
	defer conn.Close()

	timed := newWriteTimedConn(conn)
	traceCtx := httptrace.WithClientTrace(probeCtx, &httptrace.ClientTrace{
		GotFirstResponseByte: timed.freeze,
	})
	req, err := http.NewRequestWithContext(traceCtx, http.MethodGet, probeURL, nil)
	if err != nil {
		return 0, fmt.Errorf("new request: %w", withoutURL(err))
	}
	if tp := req.URL.Query().Get("tp"); tp != "" {
		req.Header.Set("traceparent", tp)
	}

	client := http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				return timed, nil
			},
			TLSClientConfig: &tls.Config{
				Time:    ntp.TimeFuncFromContext(probeCtx),
				RootCAs: A.RootPoolFromContext(probeCtx),
			},
		},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	defer client.CloseIdleConnections()
	resp, err := client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("do request: %w", withoutURL(err))
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	end := time.Now()

	start, err := timed.lastWrite(probeCtx)
	if err != nil {
		return 0, fmt.Errorf("await request write: %w", err)
	}
	return end.Sub(start), nil
}

// ValidateURL returns the ErrUnusableInput error Run would return for probeURL
// before dialing, or nil if Run would dial.
func ValidateURL(probeURL string) error {
	_, err := probeDestination(probeURL)
	return err
}

func probeDestination(probeURL string) (M.Socksaddr, error) {
	if probeURL == "" {
		return M.Socksaddr{}, fmt.Errorf("%w: empty probe URL", ErrUnusableInput)
	}
	linkURL, err := url.Parse(probeURL)
	if err != nil {
		return M.Socksaddr{}, fmt.Errorf("%w: %w", ErrUnusableInput, withoutURL(err))
	}
	hostname := linkURL.Hostname()
	port := linkURL.Port()
	if port == "" {
		switch linkURL.Scheme {
		case "http":
			port = "80"
		case "https":
			port = "443"
		}
	}
	if hostname == "" || port == "" {
		return M.Socksaddr{}, fmt.Errorf("%w: no host or port in probe URL", ErrUnusableInput)
	}
	return M.ParseSocksaddrHostPortStr(hostname, port), nil
}

// withoutURL returns err, or the error a *url.Error in its chain wraps, with
// any URL query or userinfo cut from its text: a *url.Error's text holds the
// whole probe URL, and the error it wraps can quote a response's Location,
// either of which can carry credentials.
func withoutURL(err error) error {
	if ue, ok := errors.AsType[*url.Error](err); ok {
		err = ue.Err
	}
	return redactedError{err}
}

// urlSecrets matches a URL's query, up to the unescaped double quote that
// ends a Go-quoted string, and its userinfo through the last @ before the
// path: a malformed URL's password may hold an unescaped @, ? or #.
var urlSecrets = regexp.MustCompile(`\?(?:\\.|[^"\\])*|//(?:\\.|[^/"\\])*@`)

// redactedError is an error whose text has any URL query or userinfo cut.
type redactedError struct{ err error }

func (e redactedError) Error() string {
	return urlSecrets.ReplaceAllStringFunc(e.err.Error(), func(m string) string {
		if m[0] == '?' {
			return "?REDACTED"
		}
		return "//REDACTED@"
	})
}

func (e redactedError) Unwrap() error { return e.err }

// writeTimedConn records when its most recent Write returned, counting only
// writes that started before the first response byte. For a bodyless GET the
// last of those is the request itself, completed only once any handshake the
// outbound runs on first write is done. Later writes, such as a TLS
// close_notify at body EOF, do not count. A write still in flight when the
// response arrives counts from when it started, since its return says nothing
// about when its bytes left.
type writeTimedConn struct {
	net.Conn
	mu       sync.Mutex
	last     time.Time
	frozen   bool
	inFlight int
	settled  chan struct{}
}

func newWriteTimedConn(conn net.Conn) *writeTimedConn {
	return &writeTimedConn{Conn: conn, settled: make(chan struct{})}
}

func (c *writeTimedConn) Write(b []byte) (int, error) {
	c.mu.Lock()
	counts := !c.frozen
	if counts {
		c.inFlight++
	}
	c.mu.Unlock()
	called := time.Now()
	n, err := c.Conn.Write(b)
	if counts {
		c.mu.Lock()
		if c.frozen {
			c.last = called
		} else {
			c.last = time.Now()
		}
		c.inFlight--
		c.settleLocked()
		c.mu.Unlock()
	}
	return n, err
}

func (c *writeTimedConn) freeze() {
	c.mu.Lock()
	if !c.frozen {
		c.frozen = true
		c.settleLocked()
	}
	c.mu.Unlock()
}

func (c *writeTimedConn) settleLocked() {
	if c.frozen && c.inFlight == 0 {
		close(c.settled)
	}
}

// errNoRequestWrite is returned when the response began before any write.
var errNoRequestWrite = errors.New("response began before the request was written")

// lastWrite waits for every counted write to return, then reports when the
// last of them did.
func (c *writeTimedConn) lastWrite(ctx context.Context) (time.Time, error) {
	select {
	case <-c.settled:
	case <-ctx.Done():
		return time.Time{}, ctx.Err()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.last.IsZero() {
		return time.Time{}, errNoRequestWrite
	}
	return c.last, nil
}
