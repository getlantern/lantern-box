package outboundeval

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	A "github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing/common/json/badoption"
	"github.com/sagernet/sing/common/ntp"
	"github.com/sagernet/sing/common/x/list"
	"github.com/sagernet/sing/service"
	"github.com/sagernet/sing/service/pause"
	"github.com/stretchr/testify/require"
)

func liveService(t *testing.T, path string, handler http.HandlerFunc) (*Service, *assignmentTestManager) {
	t.Helper()
	m := &assignmentTestManager{outbounds: map[string]A.Outbound{"direct": testControl()}}
	ctx := service.ContextWith[A.OutboundManager](targetContext(context.Background()), m)
	ctx = service.ContextWith[ntp.TimeService](ctx, liveTime{})
	opts := testOptions()
	opts.StartIdle = true
	opts.Token, opts.CountryCode = "", ""
	opts.PollInterval = badoption.Duration(time.Millisecond)
	opts.StatePath = path
	created, err := NewService(ctx, log.NewNOPFactory().Logger(), "eval", opts)
	require.NoError(t, err)
	s := created.(*Service)
	s.makeRunner = func(ctx context.Context, g Grant) *runner {
		r := s.newRunner(ctx, g)
		r.api.http.Transport = handlerTransport{handler: handler}
		r.measure = reachableMeasure
		return r
	}
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	return s, m
}

func testGrant(token string) *Grant {
	return &Grant{
		Token: token, CountryCode: "nl", ExpiresAt: time.Now().Add(time.Hour),
		MaxResponseBytes: defaultMaxResponseBytes, MaxAssignmentBytes: defaultMaxAssignmentBytes,
	}
}

func TestLiveGrantLifecycle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		api := newControlAPI()
		handler := api.handler(t)
		var tokens []string
		s, m := liveService(t, "", func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/assignments" || r.URL.Path == "/reports" {
				tokens = append(tokens, r.Header.Get("Authorization"))
			}
			handler(w, r)
		})
		require.NoError(t, s.Start(A.StartStateStarted))
		time.Sleep(time.Minute)
		synctest.Wait()
		require.Empty(t, tokens)
		g := testGrant("a")
		require.NoError(t, s.Update(g))
		g.Token = "b"
		time.Sleep(time.Second)
		synctest.Wait()
		require.Equal(t, []string{"Bearer a", "Bearer a"}, tokens)
		require.NoError(t, s.Update(g))
		time.Sleep(time.Second)
		synctest.Wait()
		require.NoError(t, s.Update(nil))
		synctest.Wait()
		require.NoError(t, s.Update(testGrant("a")))
		time.Sleep(time.Second)
		synctest.Wait()
		require.Equal(t, []string{"Bearer a", "Bearer a", "Bearer b", "Bearer b"}, tokens)
		require.Len(t, api.reports(), 2)
		assertOutboundsClosed(t, m.created)
		require.NoError(t, s.Close())
		require.ErrorIs(t, s.Update(g), os.ErrClosed)
	})
}

func TestUpdateWaitsForPreviousRunAndCoalesces(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		cancelled := make(chan struct{})
		var tokens []string
		s, _ := liveService(t, "", func(w http.ResponseWriter, r *http.Request) {
			tokens = append(tokens, r.Header.Get("Authorization"))
			if len(tokens) == 1 {
				<-r.Context().Done()
				close(cancelled)
				<-release
			}
			w.WriteHeader(http.StatusServiceUnavailable)
		})
		g := testGrant("a")
		require.NoError(t, s.Update(g))
		require.NoError(t, s.Start(A.StartStateStarted))
		time.Sleep(time.Second)
		synctest.Wait()
		require.NoError(t, s.Update(g))
		time.Sleep(time.Second)
		synctest.Wait()
		select {
		case <-cancelled:
			t.Fatal("identical grant canceled acquisition")
		default:
		}
		require.NoError(t, s.Update(testGrant("b")))
		<-cancelled
		require.NoError(t, s.Update(testGrant("c")))
		time.Sleep(time.Minute)
		synctest.Wait()
		require.Equal(t, []string{"Bearer a"}, tokens)
		close(release)
		time.Sleep(time.Second)
		synctest.Wait()
		require.Equal(t, []string{"Bearer a", "Bearer c"}, tokens)
	})
}

func TestCloseTimeoutKeepsStateExclusive(t *testing.T) {
	testStateHandoff(t, false)
}

func TestCloseTimeoutKeepsAliasedStateExclusive(t *testing.T) {
	testStateHandoff(t, true)
}

func testStateHandoff(t *testing.T, alias bool) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "state")
		other := path
		if alias {
			link := filepath.Join(t.TempDir(), "alias")
			if err := os.Symlink(dir, link); err != nil {
				t.Skipf("directory symlink unavailable: %v", err)
			}
			other = filepath.Join(link, "state")
		}
		release := make(chan struct{})
		first, _ := liveService(t, path, func(w http.ResponseWriter, r *http.Request) {
			<-release
			w.WriteHeader(http.StatusServiceUnavailable)
		})
		require.NoError(t, first.Start(A.StartStateStarted))
		require.NoError(t, first.Update(testGrant("a")))
		time.Sleep(time.Second)
		synctest.Wait()
		start := time.Now()
		require.NoError(t, first.Close())
		require.Equal(t, closeGracePeriod, time.Since(start))
		api := newControlAPI()
		second, _ := liveService(t, other, api.handler(t))
		require.NoError(t, second.Start(A.StartStateStarted))
		require.NoError(t, second.Update(testGrant("a")))
		time.Sleep(time.Minute)
		synctest.Wait()
		require.Empty(t, api.reports())
		close(release)
		time.Sleep(time.Second)
		synctest.Wait()
		require.Len(t, api.reports(), 1)
	})
}

func TestGrantStopsDuringMeasurement(t *testing.T) {
	for _, reason := range []string{"expiry", "withdrawal", "invalid", "expired", "replacement"} {
		t.Run(reason, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				api := newControlAPI()
				s, m := liveService(t, "", api.handler(t))
				makeRunner := s.makeRunner
				s.makeRunner = func(ctx context.Context, g Grant) *runner {
					r := makeRunner(ctx, g)
					if g.Token == "a" {
						r.measure = func(_ context.Context, out A.Outbound, _ string) Attempt {
							<-out.(*managedTestOutbound).closed
							return Attempt{FailureCode: failureCanceled}
						}
					}
					return r
				}
				g := testGrant("a")
				g.ExpiresAt = time.Now().Add(time.Minute)
				require.NoError(t, s.Start(A.StartStateStarted))
				require.NoError(t, s.Update(g))
				time.Sleep(time.Second)
				synctest.Wait()
				require.Len(t, m.created, 2)
				switch reason {
				case "expiry":
					time.Sleep(time.Minute)
				case "withdrawal":
					require.NoError(t, s.Update(nil))
				case "invalid":
					g.MaxAssignmentBytes = 0
					require.Error(t, s.Update(g))
				case "expired":
					g.ExpiresAt = time.Now()
					require.NoError(t, s.Update(g))
				case "replacement":
					require.NoError(t, s.Update(testGrant("b")))
				}
				synctest.Wait()
				assertOutboundsClosed(t, m.created)
				require.Empty(t, api.reports())
				if reason == "replacement" {
					time.Sleep(time.Second)
					synctest.Wait()
					require.Len(t, api.reports(), 1)
				}
			})
		})
	}
}

func TestLiveBudgetIncludesPreviousMeasurement(t *testing.T) {
	for _, storage := range []string{"memory", "disk"} {
		t.Run(storage, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var path string
				if storage == "disk" {
					path = filepath.Join(t.TempDir(), "state")
				}
				api := newControlAPI()
				api.assignment = func() Assignment {
					a := serverAssignment()
					a.Sample.FreshSessionDelayMS = 1000
					return a
				}
				handler, count, key := countingAcquires(t, api.handler(t))
				s, m := liveService(t, path, handler)
				g := testGrant("a")
				require.NoError(t, s.Start(A.StartStateStarted))
				require.NoError(t, s.Update(g))
				time.Sleep(1500 * time.Millisecond)
				synctest.Wait()
				require.Len(t, m.created, 2)
				first := key.Load()
				g.MaxAssignmentBytes = g.MaxResponseBytes * validAssignment().Sample.fetches()
				require.NoError(t, s.Update(g))
				time.Sleep(time.Minute)
				synctest.Wait()
				require.EqualValues(t, 2, count.Load())
				require.Equal(t, first, key.Load())
				require.Len(t, m.created, 2)
				require.Empty(t, api.reports())
			})
		})
	}
}

func TestLiveGrantAcceptedDuringReplacement(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "state")
		api := newControlAPI()
		handler := api.handler(t)
		var s *Service
		s, _ = liveService(t, path, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/reports" && r.Header.Get("Authorization") == "Bearer a" {
				if err := s.Update(testGrant("b")); err != nil {
					t.Error(err)
				}
			}
			handler(w, r)
		})
		require.NoError(t, s.Start(A.StartStateStarted))
		require.NoError(t, s.Update(testGrant("a")))
		time.Sleep(time.Second)
		synctest.Wait()
		for _, token := range []string{"a", "b"} {
			spent, err := tokenRecorded(path, token)
			require.NoError(t, err)
			require.True(t, spent)
		}
		require.Len(t, api.reports(), 2)
	})
}

func TestGrantExpiryDuringBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		calls := 0
		s, _ := liveService(t, "", func(w http.ResponseWriter, r *http.Request) {
			calls++
			w.WriteHeader(http.StatusBadGateway)
		})
		g := testGrant("a")
		g.ExpiresAt = time.Now().Add(time.Second)
		require.NoError(t, s.Start(A.StartStateStarted))
		require.NoError(t, s.Update(g))
		time.Sleep(time.Hour)
		synctest.Wait()
		require.Equal(t, 1, calls)
	})
}

func TestConcurrentUpdateAndClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _ := liveService(t, "", newControlAPI().handler(t))
		require.NoError(t, s.Start(A.StartStateStarted))
		for range 10 {
			go func() {
				if err := s.Update(testGrant("a")); err != nil && err != os.ErrClosed {
					t.Error(err)
				}
			}()
			go func() {
				if err := s.Close(); err != nil {
					t.Error(err)
				}
			}()
		}
		synctest.Wait()
		require.ErrorIs(t, s.Update(nil), os.ErrClosed)
	})
}

func TestLiveGrantResumesOnlyItsOwnReport(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		api := newControlAPI()
		handler := api.handler(t)
		var requests []string
		s, _ := liveService(t, "", func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/attestations" {
				handler(w, r)
				return
			}
			requests = append(requests, r.Header.Get("Authorization")+r.URL.Path)
			if len(requests) == 2 {
				<-r.Context().Done()
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			handler(w, r)
		})
		require.NoError(t, s.Start(A.StartStateStarted))
		for _, token := range []string{"a", "b", "a"} {
			require.NoError(t, s.Update(testGrant(token)))
			time.Sleep(time.Second)
			synctest.Wait()
		}
		require.Equal(t, []string{
			"Bearer a/assignments", "Bearer a/reports",
			"Bearer b/assignments", "Bearer b/reports",
			"Bearer a/reports",
		}, requests)
		require.Len(t, api.reports(), 2)
	})
}

type grantLog struct {
	log.ContextLogger
	recorder
}

func (l *grantLog) Debug(args ...any) { l.record(fmt.Sprint(args...)) }
func (l *grantLog) Info(args ...any)  { l.record(fmt.Sprint(args...)) }
func (l *grantLog) Warn(args ...any)  { l.record(fmt.Sprint(args...)) }
func (l *grantLog) Trace(args ...any) { l.record(fmt.Sprint(args...)) }

func TestGrantLogsOmitCredentials(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "private-state")
		s, _ := liveService(t, path, newControlAPI().handler(t))
		logs := &grantLog{ContextLogger: s.logger}
		s.logger = logs
		require.NoError(t, s.Start(A.StartStateStarted))
		g := testGrant("secret-first")
		require.NoError(t, s.Update(g))
		time.Sleep(time.Second)
		g.MaxResponseBytes /= 2
		require.NoError(t, s.Update(g))
		g.Token = "secret-second"
		g.ExpiresAt = time.Now().Add(time.Microsecond)
		require.NoError(t, s.Update(g))
		time.Sleep(time.Second)
		synctest.Wait()
		require.NoError(t, s.Update(nil))
		g.CountryCode = "private-country"
		require.Error(t, s.Update(g))
		require.NoError(t, s.Close())
		output := strings.Join(logs.recorded(), "\n")
		for _, event := range []string{"grant received", "grant updated", "grant replaced", "grant expired", "grant withdrawn", "grant rejected"} {
			require.Contains(t, output, event)
		}
		for _, sensitive := range []string{"secret-first", "secret-second", path, "report-token", "private-country", "PRIVATE-COUNTRY"} {
			require.NotContains(t, output, sensitive)
		}
	})
}

func TestGrantRetryAfterStateFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "missing")
		path := filepath.Join(dir, "state")
		api := newControlAPI()
		handler, count, _ := countingAcquires(t, api.handler(t))
		s, _ := liveService(t, path, handler)
		g := testGrant("a")
		require.NoError(t, s.Start(A.StartStateStarted))
		require.NoError(t, s.Update(g))
		synctest.Wait()
		require.NoError(t, os.Mkdir(dir, 0700))
		require.NoError(t, os.WriteFile(path, []byte("{"), 0600))
		require.NoError(t, s.Update(g))
		synctest.Wait()
		require.NoError(t, os.Remove(path))
		time.Sleep(time.Minute)
		require.Zero(t, count.Load())
		require.NoError(t, s.Update(g))
		time.Sleep(time.Second)
		synctest.Wait()
		require.Len(t, api.reports(), 1)
		require.NoError(t, s.Update(g))
		time.Sleep(time.Second)
		synctest.Wait()
		require.EqualValues(t, 1, count.Load())
	})
}

func TestGrantHandoffWaitsForClock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		api := newControlAPI()
		s, _ := liveService(t, "", api.handler(t))
		clock := &blockingClock{release: make(chan struct{})}
		makeRunner := s.makeRunner
		var started []string
		s.makeRunner = func(ctx context.Context, g Grant) *runner {
			started = append(started, g.Token)
			r := makeRunner(ctx, g)
			if g.Token == "a" {
				r.clock = clock
			}
			return r
		}
		require.NoError(t, s.Start(A.StartStateStarted))
		require.NoError(t, s.Update(testGrant("a")))
		synctest.Wait()
		require.NoError(t, s.Update(testGrant("b")))
		time.Sleep(time.Minute)
		synctest.Wait()
		require.Equal(t, []string{"a"}, started)
		close(clock.release)
		time.Sleep(time.Second)
		synctest.Wait()
		require.True(t, clock.closed.Load())
		require.Equal(t, []string{"a", "b"}, started)
		require.Len(t, api.reports(), 1)
	})
}

type trackedPause struct {
	pause.Manager
	callbacks list.List[pause.Callback]
}

func (p *trackedPause) RegisterCallback(fn pause.Callback) *list.Element[pause.Callback] {
	return p.callbacks.PushBack(fn)
}

func (p *trackedPause) UnregisterCallback(e *list.Element[pause.Callback]) {
	p.callbacks.Remove(e)
}

func TestPrivateClockReleasesPauseCallback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := pause.WithDefaultManager(targetContext(context.Background()))
		manager := &trackedPause{Manager: service.FromContext[pause.Manager](ctx)}
		service.MustRegister[pause.Manager](ctx, manager)
		created, err := NewService(ctx, log.NewNOPFactory().Logger(), "eval", testOptions())
		require.NoError(t, err)
		s := created.(*Service)
		s.ntpOptions.Dialer = &stubOutbound{address: "bad address"}
		r := s.newRunner(s.ctx, s.desired)
		require.Same(t, manager, service.FromContext[pause.Manager](r.ctx))
		r.done = make(chan struct{})
		go r.run()
		synctest.Wait()
		require.Equal(t, 1, manager.callbacks.Len())
		require.NoError(t, s.Close())
		require.NoError(t, r.stop())
		<-r.clockDone
		require.Zero(t, manager.callbacks.Len())
	})
}
