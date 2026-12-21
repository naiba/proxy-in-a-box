package mitm

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestDelayedTunnelWinner(t *testing.T) {
	for _, winner := range []int{1, 2} {
		t.Run(fmt.Sprintf("winner_%d", winner), func(t *testing.T) {
			secondStarted, loserClosed := make(chan struct{}), make(chan struct{})
			var exits []string
			for index := 1; index <= 2; index++ {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Method != "CONNECT" || r.Host != "target.test:443" {
						t.Errorf("unexpected handshake %s %s", r.Method, r.Host)
					}
					if index == 2 {
						close(secondStarted)
					}
					if index != winner {
						<-r.Context().Done()
						close(loserClosed)
						return
					}
					select {
					case <-secondStarted:
					case <-r.Context().Done():
						return
					}
					conn, _, err := w.(http.Hijacker).Hijack()
					if err != nil {
						t.Error(err)
						return
					}
					defer conn.Close()
					conn.SetDeadline(time.Now().Add(2 * time.Second))
					io.WriteString(conn, "HTTP/1.1 200 OK\r\n\r\n")
					io.Copy(conn, conn)
				}))
				defer server.Close()
				exits = append(exits, server.URL)
			}
			scheduler, calls := sequenceScheduler(exits...)
			var feedback atomic.Int32
			m := &MITM{Scheduler: scheduler, UpstreamHedgeDelay: 40 * time.Millisecond, UpstreamTotalTimeout: time.Second,
				OnEndpointResult: func(uri string, _ time.Time, success bool) bool {
					if !success || uri != exits[winner-1] {
						t.Errorf("wrong feedback %s %v", uri, success)
					}
					feedback.Add(1)
					return false
				},
				OnProxyTargetFailure: func(string, string) { t.Error("loser penalized") }}
			r, o, finish := m.beginRequest(httptest.NewRequest("CONNECT", "target.test:443", nil), true)
			start := time.Now()
			conn, proto, err := m.connectTunnel(r, o, r.Host)
			o.success = err == nil
			finish()
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			if proto != "http" || time.Since(start) < 35*time.Millisecond {
				t.Fatal("unexpected early hedge", proto)
			}
			select {
			case <-loserClosed:
			case <-time.After(time.Second):
				t.Fatal("losing socket left open")
			}
			conn.SetDeadline(time.Now().Add(time.Second))
			if _, err := io.WriteString(conn, "payload"); err != nil {
				t.Fatal(err)
			}
			data := make([]byte, 7)
			if _, err := io.ReadFull(conn, data); err != nil || string(data) != "payload" {
				t.Fatalf("winner unusable: %q %v", data, err)
			}
			d := m.RequestDiagnostics(time.Now())
			for _, s := range []RequestOutcomes{d.All, d.Recent} {
				if s.Completed != 1 || s.Succeeded != 1 || s.Hedges != 1 || s.HedgeWins != uint64(winner-1) || s.SuccessByAttempt[winner-1] != 1 || len(s.Failures) != 0 || s.Exhausted != 0 || calls.Load() != 2 || feedback.Load() != 1 {
					t.Fatalf("calls=%d feedback=%d outcomes=%+v", calls.Load(), feedback.Load(), s)
				}
			}
		})
	}
}

func TestTunnelCancellationAndHedgeLimit(t *testing.T) {
	for _, tc := range []struct {
		name        string
		delay       time.Duration
		limit, want int
	}{{"parallel", 20 * time.Millisecond, 5, 2}, {"disabled", -time.Second, 5, 1}, {"one_attempt", time.Millisecond, 1, 1}} {
		t.Run(tc.name, func(t *testing.T) {
			var started, closed atomic.Int32
			var exits []string
			servers := make([]*httptest.Server, 3)
			for i := range servers {
				servers[i] = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { started.Add(1); <-r.Context().Done(); closed.Add(1) }))
				exits = append(exits, servers[i].URL)
			}
			scheduler, calls := sequenceScheduler(exits...)
			m := &MITM{Scheduler: scheduler, UpstreamHedgeDelay: tc.delay, MaxUpstreamAttempts: tc.limit, OnEndpointResult: func(string, time.Time, bool) bool { t.Error("cancellation penalized"); return false }, OnProxyTargetFailure: func(string, string) { t.Error("target penalized") }}
			ctx, cancel := context.WithTimeout(t.Context(), 180*time.Millisecond)
			defer cancel()
			m.serve(httptest.NewRecorder(), httptest.NewRequestWithContext(ctx, "CONNECT", "target.test:443", nil))
			for _, server := range servers {
				server.Close()
			}
			d := m.RequestDiagnostics(time.Now())
			for _, s := range []RequestOutcomes{d.All, d.Recent} {
				if calls.Load() != int32(tc.want) || started.Load() != int32(tc.want) || closed.Load() != started.Load() || s.Completed != 1 || s.Succeeded != 0 || s.CanceledByStage["proxy_handshake"] != 1 || s.CanceledByAttempts[tc.want] != 1 || s.CanceledAfter[0] != 1 || s.BudgetExpired != 0 || s.Failures["client_canceled"] != 1 || s.Hedges != uint64(tc.want-1) || s.HedgeWins != 0 {
					t.Fatalf("calls=%d started=%d closed=%d %+v", calls.Load(), started.Load(), closed.Load(), s)
				}
			}
		})
	}
}

func TestHedgedFailuresRespectSharedAttemptLimit(t *testing.T) {
	var exits []string
	for range 6 {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			time.Sleep(50 * time.Millisecond)
			w.WriteHeader(http.StatusForbidden)
		}))
		defer server.Close()
		exits = append(exits, server.URL)
	}
	scheduler, calls := sequenceScheduler(exits...)
	var rejected atomic.Int32
	m := MITM{Scheduler: scheduler, UpstreamHedgeDelay: 5 * time.Millisecond, OnProxyTargetFailure: func(string, string) { rejected.Add(1) }, OnEndpointResult: func(string, time.Time, bool) bool { t.Error("target rejection penalized endpoint"); return false }}
	response := httptest.NewRecorder()
	m.serve(response, httptest.NewRequest("CONNECT", "target.test:443", nil))
	s := m.RequestDiagnostics(time.Now()).All
	if calls.Load() != 5 || rejected.Load() != 5 || response.Code != http.StatusBadGateway || s.Exhausted != 1 || s.Completed != 1 || s.Succeeded != 0 || s.Hedges == 0 || s.HedgeWins != 0 || s.Failures["connect_rejected"] != 5 {
		t.Fatalf("calls=%d rejected=%d status=%d stats=%+v", calls.Load(), rejected.Load(), response.Code, s)
	}
}

func TestTunnelKeepsFirstDialDuringSpeculativeSelection(t *testing.T) {
	for _, blocked := range []bool{false, true} {
		triggered := make(chan struct{})
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-triggered:
				w.WriteHeader(200)
			case <-r.Context().Done():
			}
		}))
		defer server.Close()
		var calls atomic.Int32
		m := &MITM{UpstreamHedgeDelay: 20 * time.Millisecond, UpstreamTotalTimeout: time.Second, Scheduler: func(r *http.Request) (string, error) {
			if calls.Add(1) == 1 {
				return server.URL, nil
			}
			close(triggered)
			if blocked {
				<-r.Context().Done()
			}
			return "", errors.New("no other exit")
		}}
		r, o, finish := m.beginRequest(httptest.NewRequest("CONNECT", "target.test:443", nil), true)
		conn, _, err := m.connectTunnel(r, o, r.Host)
		o.success = err == nil
		finish()
		if err != nil {
			t.Fatalf("blocked=%v: %v", blocked, err)
		}
		conn.Close()
		if o.winningAttempt != 1 || o.hedges != 0 || calls.Load() != 2 || o.budgetExpired {
			t.Fatalf("blocked=%v: %+v", blocked, o)
		}
	}
}

func TestBudgetBoundsStalledCallbacks(t *testing.T) {
	for _, phase := range []string{"schedule", "feedback"} {
		t.Run(phase, func(t *testing.T) {
			entered, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
			block := func() { close(entered); <-release; close(done) }
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusProxyAuthRequired) }))
			defer server.Close()
			m := &MITM{UpstreamTotalTimeout: 100 * time.Millisecond, Scheduler: func(*http.Request) (string, error) {
				if phase == "schedule" {
					block()
				}
				return server.URL, nil
			}, OnProxyFailure: func(string) { block() }}
			completed := make(chan struct{})
			go func() {
				m.serve(httptest.NewRecorder(), httptest.NewRequest("CONNECT", "target.test:443", nil))
				close(completed)
			}()
			select {
			case <-entered:
			case <-time.After(time.Second):
				close(release)
				t.Fatal("callback not started")
			}
			select {
			case <-completed:
			case <-time.After(time.Second):
				close(release)
				t.Fatal("callback exceeded total budget")
			}
			close(release)
			<-done
			s := m.RequestDiagnostics(time.Now()).All
			if s.Completed != 1 || s.Succeeded != 0 || s.BudgetExpired != 1 || s.Failures["total_timeout"] != 1 || s.Failures["client_canceled"] != 0 || s.P99 > 500 {
				t.Fatalf("unexpected timeout %+v", s)
			}
		})
	}
}

func TestCancellationBucketsAndExpiry(t *testing.T) {
	m := &MITM{}
	now := time.Now()
	for i, elapsed := range []time.Duration{0, time.Second, 3 * time.Second, 5 * time.Second, 10 * time.Second, 10*time.Second + 1} {
		m.metrics.record(requestObservation{started: now.Add(-elapsed), cancelStage: "schedule", cancelAfter: elapsed, attempts: i}, now)
	}
	d := m.RequestDiagnostics(now)
	want := [5]uint64{2, 1, 1, 1, 1}
	for _, s := range []RequestOutcomes{d.All, d.Recent} {
		if s.CanceledAfter != want || s.CanceledByAttempts[0] != 1 || s.CanceledByStage["schedule"] != 6 {
			t.Fatalf("cancel buckets %+v", s)
		}
	}
	d.Recent.CanceledByStage["schedule"] = 99
	d = m.RequestDiagnostics(now.Add(time.Hour))
	if d.Recent.Completed != 0 || len(d.Recent.CanceledByStage) != 0 || d.All.CanceledByStage["schedule"] != 6 || d.All.CanceledAfter != want {
		t.Fatalf("expired buckets %+v", d)
	}
}
