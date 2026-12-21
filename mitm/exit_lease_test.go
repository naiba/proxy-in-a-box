package mitm

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/naiba/proxyinabox/routing"
)

func TestTierHedgePolicyAndOverrides(t *testing.T) {
	m := MITM{ReserveExit: func(*http.Request, map[string]struct{}) (routing.Lease, error) {
		return routing.Lease{}, errors.New("no exits")
	}}
	for tier, delay := range map[routing.Tier]int64{routing.Preferred: 550, routing.Regular: 350, routing.Exploration: 250, routing.Degraded: 250} {
		m.UpstreamHedgeDelay = 0
		d := m.RequestDiagnostics(time.Now())
		if d.HedgeDelay != 0 || d.AdaptiveHedgeMS[tier] != delay || m.hedgeDelayFor(tier).Milliseconds() != delay {
			t.Fatalf("adaptive %s: %+v", tier, d)
		}
		for _, fixed := range []time.Duration{-time.Second, 87 * time.Millisecond} {
			m.UpstreamHedgeDelay = fixed
			d = m.RequestDiagnostics(time.Now())
			if d.AdaptiveHedgeMS != nil || d.HedgeDelay != max(0, fixed.Milliseconds()) || m.hedgeDelayFor(tier) != max(0, fixed) {
				t.Fatalf("override %s: %+v", fixed, d)
			}
		}
	}
}

func TestHedgeTransfersOnlyWinningLease(t *testing.T) {
	loserClosed, loserReleased := make(chan struct{}), make(chan struct{})
	loser := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done(); close(loserClosed) }))
	defer loser.Close()
	winner := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { time.Sleep(15 * time.Millisecond); w.WriteHeader(200) }))
	defer winner.Close()
	var releases, feedback atomic.Int32
	var selectedAfter time.Duration
	var start time.Time
	m := MITM{UpstreamTotalTimeout: 2 * time.Second, MaxUpstreamAttempts: 2, ReserveExit: func(r *http.Request, tried map[string]struct{}) (routing.Lease, error) {
		if len(tried) == 0 {
			start = time.Now()
			return routing.Lease{URI: loser.URL, Tier: routing.Exploration, Release: func() { close(loserReleased) }, Report: func(routing.Result) bool { t.Error("loser scored"); return false }}, nil
		}
		if _, ok := tried[loser.URL]; !ok {
			t.Error("tried set omitted primary")
		}
		selectedAfter = time.Since(start)
		return routing.Lease{URI: winner.URL, Tier: routing.Regular, Release: func() { releases.Add(1) }, Report: func(result routing.Result) bool {
			if !result.Success || result.TCP <= 0 || result.Handshake < 10*time.Millisecond || result.Started.Before(start) {
				t.Errorf("winner timing = %+v", result)
			}
			feedback.Add(1)
			return false
		}}, nil
	}}
	r, o, finish := m.beginRequest(httptest.NewRequest("CONNECT", "target.test:443", nil), true)
	conn, _, err := m.connectTunnel(r, o, r.Host)
	o.success = err == nil
	finish()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if !o.hedgeWon || o.winningAttempt != 2 || feedback.Load() != 1 || releases.Load() != 0 || selectedAfter < 245*time.Millisecond || selectedAfter >= 550*time.Millisecond {
		t.Fatalf("held=%d reports=%d delay=%s observation=%+v", releases.Load(), feedback.Load(), selectedAfter, o)
	}
	for _, done := range []chan struct{}{loserReleased, loserClosed} {
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("losing dial not cleaned up")
		}
	}
	if err := conn.Close(); err != nil {
		t.Error(err)
	}
	// Both copy loops or a connection error may close a tunnel.
	_ = conn.Close()
	if releases.Load() != 1 {
		t.Fatalf("winner released %d times", releases.Load())
	}
}

func TestCanceledSelectionReturnsLease(t *testing.T) {
	for _, method := range []string{"CONNECT", "GET"} {
		t.Run(method, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			released := make(chan struct{})
			m := MITM{ReserveExit: func(r *http.Request, _ map[string]struct{}) (routing.Lease, error) {
				cancel()
				<-r.Context().Done()
				return routing.Lease{URI: "http://127.0.0.1:1", Tier: routing.Preferred, Release: func() { close(released) }, Report: func(routing.Result) bool { t.Error("canceled selection scored"); return false }}, nil
			}}
			target := "target.test:443"
			if method == "GET" {
				target = "http://target.test/"
			}
			m.serve(httptest.NewRecorder(), httptest.NewRequestWithContext(ctx, method, target, nil))
			select {
			case <-released:
			case <-time.After(time.Second):
				t.Fatal("canceled selection leaked a slot")
			}
			s := m.RequestDiagnostics(time.Now()).All
			if s.CanceledByAttempts[0] != 1 || s.Failures["client_canceled"] != 1 || s.EndpointTrips != 0 {
				t.Fatal(s)
			}
		})
	}
}

func TestTransportAndTargetOutcomesReleaseLeases(t *testing.T) {
	reject := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusForbidden) }))
	defer reject.Close()
	refused := httptest.NewServer(http.NotFoundHandler())
	refused.Close()
	for _, tc := range []struct {
		name, uri, reason string
		wantReports       int32
	}{
		{"refusal", refused.URL, "connect_refused", 1}, {"target", reject.URL, "connect_rejected", 0}, {"malformed", "unknown://invalid", "invalid_proxy", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var releases, reports, targetFailures atomic.Int32
			m := MITM{MaxUpstreamAttempts: 1, OnProxyTargetFailure: func(uri, target string) {
				if uri != tc.uri || target != "target.test:443" {
					t.Error("mismatched target callback")
				}
				targetFailures.Add(1)
			}, ReserveExit: func(*http.Request, map[string]struct{}) (routing.Lease, error) {
				return routing.Lease{URI: tc.uri, Tier: routing.Regular, Release: func() { releases.Add(1) }, Report: func(result routing.Result) bool {
					if result.Success {
						t.Error("reported success")
					}
					reports.Add(1)
					return true
				}}, nil
			}}
			m.serve(httptest.NewRecorder(), httptest.NewRequest("CONNECT", "target.test:443", nil))
			s := m.RequestDiagnostics(time.Now()).All
			if releases.Load() != 1 || reports.Load() != tc.wantReports || s.Failures[tc.reason] != 1 || s.EndpointTrips != uint64(tc.wantReports) || s.Succeeded != 0 {
				t.Fatalf("releases=%d reports=%d stats=%+v", releases.Load(), reports.Load(), s)
			}
			if tc.name == "target" && targetFailures.Load() != 1 {
				t.Fatal("missing target-only circuit")
			}
		})
	}
}

func TestHTTPLeaseCoversBodyAndExcludesOriginDelay(t *testing.T) {
	allowBody, reported := make(chan struct{}), make(chan routing.Result, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "4")
		w.WriteHeader(429)
		w.(http.Flusher).Flush()
		select {
		case <-allowBody:
			io.WriteString(w, "busy")
		case <-r.Context().Done():
		}
	}))
	defer server.Close()
	var releases atomic.Int32
	m := MITM{UpstreamTotalTimeout: 2 * time.Second, ReserveExit: func(*http.Request, map[string]struct{}) (routing.Lease, error) {
		return routing.Lease{URI: server.URL, Tier: routing.Regular, Release: func() { releases.Add(1) }, Report: func(result routing.Result) bool { reported <- result; return false }}, nil
	}}
	w := httptest.NewRecorder()
	done := make(chan struct{})
	go func() { m.Dump(w, httptest.NewRequest("GET", "http://target.test/", nil)); close(done) }()
	select {
	case result := <-reported:
		if !result.Success || result.TCP <= 0 || result.Handshake != 0 || releases.Load() != 0 {
			t.Errorf("premature release or timing %+v", result)
		}
	case <-time.After(time.Second):
		t.Error("no response header feedback")
	}
	close(allowBody)
	<-done
	if w.Code != 429 || w.Body.String() != "busy" || releases.Load() != 1 || m.RequestDiagnostics(time.Now()).All.HTTP4xx != 1 {
		t.Fatalf("response=%d %q releases=%d", w.Code, w.Body.String(), releases.Load())
	}
}
