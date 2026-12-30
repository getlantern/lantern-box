package probe

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/getlantern/lantern-box/adapter"
)

func TestProbePurpose(t *testing.T) {
	ctx := t.Context()
	require.False(t, adapter.IsProbe(ctx))
	require.False(t, adapter.IsBackgroundProbe(ctx))
	out := &stubOutbound{dial: func(ctx context.Context) (net.Conn, error) {
		assert.True(t, adapter.IsProbe(ctx))
		if adapter.IsBackgroundProbe(ctx) {
			return nil, adapter.ErrProbeSkipped
		}
		return nil, assert.AnError
	}}
	_, err := Run(ctx, out, "http://probe.test/", time.Second)
	require.ErrorIs(t, err, adapter.ErrProbeSkipped)
	_, err = Measure(ctx, out, "http://probe.test/", time.Second, 0)
	require.ErrorIs(t, err, assert.AnError)
}

func TestProbeSendsChromeUserAgent(t *testing.T) {
	chromeUA := regexp.MustCompile(`^Mozilla/5\.0 \([^)]+\) AppleWebKit/537\.36 \(KHTML, like Gecko\) Chrome/\d+\.\d+\.\d+\.\d+ Safari/537\.36$`)

	for _, method := range []string{"Measure", "Run"} {
		t.Run(method, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Regexp(t, chromeUA, r.UserAgent())
				w.WriteHeader(http.StatusNoContent)
			}))
			defer srv.Close()

			var conns []*trackedConn
			out := &stubOutbound{dial: dialerFor(srv.Listener.Addr().String(), &conns)}

			if method == "Measure" {
				_, err := Measure(context.Background(), out, srv.URL, time.Second, 0)
				require.NoError(t, err)
			} else {
				_, err := Run(context.Background(), out, srv.URL, time.Second)
				require.NoError(t, err)
			}
		})
	}
}

func TestMeasure_RecordsStatusBytesAndTiming(t *testing.T) {
	body := strings.Repeat("x", 4096)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTeapot)
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()
	var conns []*trackedConn
	out := &stubOutbound{dial: dialerFor(srv.Listener.Addr().String(), &conns)}

	result, err := Measure(context.Background(), out, srv.URL, time.Second, 0)

	require.NoError(t, err)
	assert.Equal(t, http.StatusTeapot, result.HTTPStatus)
	assert.EqualValues(t, len(body), result.BytesRead)
	assert.Positive(t, result.ThroughputBytesPerSecond)
	assert.Positive(t, result.TimeToHeaders)
	assert.GreaterOrEqual(t, result.Elapsed, result.TimeToHeaders)
	require.Len(t, conns, 1)
	assert.True(t, conns[0].closed.Load())
}

func TestMeasure_StopsAtTheByteLimit(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(strings.Repeat("x", 8192)))
	}))
	defer srv.Close()
	var conns []*trackedConn
	out := &stubOutbound{dial: dialerFor(srv.Listener.Addr().String(), &conns)}

	result, err := Measure(context.Background(), out, srv.URL, time.Second, 1024)

	require.NoError(t, err)
	assert.EqualValues(t, 1024, result.BytesRead)
}

func TestMeasure_ReportsTheStageItFailedAt(t *testing.T) {
	const spent = 20 * time.Millisecond
	out := &stubOutbound{dial: func(context.Context) (net.Conn, error) {
		time.Sleep(spent)
		return nil, errors.New("no route")
	}}

	result, err := Measure(context.Background(), out, "http://192.0.2.1/x", time.Second, 0)

	assert.ErrorIs(t, err, ErrDial)
	// A path that never opened still reports how long it took to find that out.
	assert.GreaterOrEqual(t, result.Elapsed, spent)
}

func TestMeasure_ReturnsWhenADialIgnoresItsContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		late := &trackedConn{}
		out := &stubOutbound{dial: func(context.Context) (net.Conn, error) {
			<-release
			client, server := net.Pipe()
			server.Close()
			late.Conn = client
			return late, nil
		}}
		start := time.Now()

		_, err := Measure(context.Background(), out, "http://192.0.2.1/x", time.Second, 0)

		assert.ErrorIs(t, err, ErrDial)
		assert.Equal(t, time.Second, time.Since(start))
		close(release)
		synctest.Wait()
		assert.True(t, late.closed.Load(), "a connection the dial returns late is closed")
	})
}

func TestMeasure_AsksForAnUncompressedBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Empty(t, r.Header.Get("Accept-Encoding"))
	}))
	defer srv.Close()
	var conns []*trackedConn
	out := &stubOutbound{dial: dialerFor(srv.Listener.Addr().String(), &conns)}

	_, err := Measure(context.Background(), out, srv.URL, time.Second, 0)

	require.NoError(t, err)
}

type deferredHandshakeConn struct{ net.Conn }

func (deferredHandshakeConn) NeedHandshake() bool { return true }

func TestMeasure_TimesADeferredHandshakeFromAfterTheDial(t *testing.T) {
	const dialCost = 400 * time.Millisecond
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer srv.Close()
	out := &stubOutbound{dial: func(ctx context.Context) (net.Conn, error) {
		time.Sleep(dialCost)
		c, err := (&net.Dialer{}).DialContext(ctx, "tcp", srv.Listener.Addr().String())
		if err != nil {
			return nil, err
		}
		return deferredHandshakeConn{c}, nil
	}}

	result, err := Measure(context.Background(), out, srv.URL, 5*time.Second, 0)

	require.NoError(t, err)
	assert.Less(t, result.TimeToHeaders, dialCost)
	assert.Less(t, result.Elapsed, dialCost)
}
