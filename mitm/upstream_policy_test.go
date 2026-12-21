package mitm

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func TestRetryPolicyDefaultsAndBounds(t *testing.T) {
	for _, maxAttempts := range []int{0, -1, 5, 11} {
		m := &MITM{MaxUpstreamAttempts: maxAttempts, UpstreamTotalTimeout: -1, UpstreamConnectTimeout: -1}
		got := m.RequestDiagnostics(time.Now())
		want := 5
		if maxAttempts > 10 {
			want = 10
		}
		if got.MaxAttempts != want || got.ConnectTimeout != 2000 || got.HedgeDelay != 600 || got.TotalTimeout != 20000 || got.All.Completed != 0 || got.Recent.SuccessRate != 0 || got.Recent.P99 != 0 {
			t.Fatalf("configuration %d: %+v", maxAttempts, got)
		}
	}
	for _, method := range []string{"GET", "HEAD", "OPTIONS", "TRACE", "POST", "PATCH", "PUT", "DELETE"} {
		r := httptest.NewRequest(method, "http://target.test/", nil)
		want := method == "GET" || method == "HEAD" || method == "OPTIONS" || method == "TRACE"
		if isSafeToRetry(r) != want {
			t.Fatalf("wrong retry eligibility for %s", method)
		}
		r.Body = io.NopCloser(strings.NewReader("payload"))
		if isSafeToRetry(r) {
			t.Fatalf("body replayable for %s", method)
		}
	}
}

func TestHTTPFifthExitAndRetryExhaustion(t *testing.T) {
	var hits atomic.Int32
	var exits []string
	for i := 1; i <= 5; i++ {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			if i < 5 {
				w.WriteHeader(407)
				return
			}
			w.WriteHeader(503)
			io.WriteString(w, "origin unavailable")
		}))
		defer server.Close()
		exits = append(exits, server.URL)
	}
	scheduler, calls := sequenceScheduler(exits[0], exits[0], exits[1], exits[2], exits[3], exits[4])
	m := &MITM{Scheduler: scheduler}
	w := httptest.NewRecorder()
	m.serve(w, httptest.NewRequest("GET", "http://target.test/page", nil))
	s := m.RequestDiagnostics(time.Now()).Recent
	if w.Code != 503 || w.Body.String() != "origin unavailable" || calls.Load() != 6 || hits.Load() != 5 || s.Completed != 1 || s.Succeeded != 1 || s.SuccessByAttempt[4] != 1 || s.HTTP5xx != 1 || s.Failures["proxy_auth"] != 4 || s.Exhausted != 0 || s.Tunnels != 0 {
		t.Fatalf("response=%d %q hits=%d calls=%d stats=%+v", w.Code, w.Body.String(), hits.Load(), calls.Load(), s)
	}
	m.Scheduler, calls = sequenceScheduler(exits...)
	m.MaxUpstreamAttempts = 4
	w = httptest.NewRecorder()
	m.serve(w, httptest.NewRequest("GET", "http://target.test/page", nil))
	s = m.RequestDiagnostics(time.Now()).All
	if w.Code != 502 || calls.Load() != 4 || s.Completed != 2 || s.Succeeded != 1 || s.SuccessRate != 0.5 || s.Exhausted != 1 || s.Failures["proxy_auth"] != 8 || s.BudgetExpired != 0 {
		t.Fatalf("exhaustion status=%d calls=%d stats=%+v", w.Code, calls.Load(), s)
	}
}

func TestHTTPUploadNeverReplayed(t *testing.T) {
	for _, method := range []string{"POST", "GET"} {
		t.Run(method, func(t *testing.T) {
			received := make(chan string, 2)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
				}
				received <- string(body)
				w.WriteHeader(407)
			}))
			defer server.Close()
			scheduler, calls := sequenceScheduler(server.URL, server.URL)
			m := &MITM{Scheduler: scheduler}
			w := httptest.NewRecorder()
			m.serve(w, httptest.NewRequest(method, "http://target.test/", strings.NewReader("send once")))
			s := m.RequestDiagnostics(time.Now()).All
			if calls.Load() != 1 || len(received) != 1 || <-received != "send once" || w.Code != 502 || s.Exhausted != 0 || s.Failures["proxy_auth"] != 1 {
				t.Fatalf("%s calls=%d status=%d %+v", method, calls.Load(), w.Code, s)
			}
		})
	}
}

func TestSharedBudgetBoundsHTTPAndTunnel(t *testing.T) {
	for _, phase := range []string{"http_headers", "http_body", "connect", "socks5"} {
		t.Run(phase, func(t *testing.T) {
			closed := make(chan struct{}, 1)
			var endpointCalls atomic.Int32
			var exit string
			if phase == "socks5" {
				listener, err := net.Listen("tcp", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				defer listener.Close()
				exit = "socks5://" + listener.Addr().String()
				go func() {
					conn, err := listener.Accept()
					if err != nil {
						return
					}
					defer conn.Close()
					conn.SetReadDeadline(time.Now().Add(2 * time.Second))
					if _, err = io.ReadFull(conn, make([]byte, 3)); err == nil {
						if _, err = conn.Read(make([]byte, 1)); errors.Is(err, io.EOF) {
							closed <- struct{}{}
						}
					}
				}()
			} else {
				silent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if phase == "http_body" {
						w.Header().Set("Content-Length", "20")
						w.WriteHeader(200)
						w.(http.Flusher).Flush()
					}
					select {
					case <-r.Context().Done():
						closed <- struct{}{}
					case <-time.After(2 * time.Second):
					}
				}))
				defer silent.Close()
				exit = silent.URL
			}
			first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { time.Sleep(70 * time.Millisecond); w.WriteHeader(407) }))
			defer first.Close()
			scheduler, calls := sequenceScheduler(first.URL, exit, "http://127.0.0.1:1")
			m := &MITM{Scheduler: scheduler, UpstreamTotalTimeout: 200 * time.Millisecond, OnEndpointResult: func(_ string, _ time.Time, success bool) bool {
				if !success {
					endpointCalls.Add(1)
				}
				return false
			}}
			method, target := "GET", "http://target.test/"
			if phase == "connect" || phase == "socks5" {
				method, target = "CONNECT", "target.test:443"
			}
			start := time.Now()
			w := httptest.NewRecorder()
			m.serve(w, httptest.NewRequest(method, target, nil))
			elapsed := time.Since(start)
			s := m.RequestDiagnostics(time.Now()).All
			if elapsed < 170*time.Millisecond || elapsed > time.Second || calls.Load() != 2 || w.Code != 502 || s.BudgetExpired != 1 || s.Failures["total_timeout"] != 1 || s.Failures["proxy_auth"] != 1 || s.Exhausted != 0 || s.Succeeded != 0 || endpointCalls.Load() != 0 {
				t.Fatalf("elapsed=%s calls=%d status=%d endpoint failures=%d stats=%+v", elapsed, calls.Load(), w.Code, endpointCalls.Load(), s)
			}
			select {
			case <-closed:
			case <-time.After(time.Second):
				t.Fatal("upstream stayed open after budget")
			}
		})
	}
}

func TestProxyConnectTimeoutAndTLSAreDistinct(t *testing.T) {
	silent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
		}
	}))
	defer silent.Close()
	target := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Error("untrusted origin received a request") }))
	defer target.Close()
	forward := newConnectProxy(t)
	defer forward.Close()
	scheduler, calls := sequenceScheduler(silent.URL, forward.URL)
	var transportFailures atomic.Int32
	m := &MITM{Scheduler: scheduler, MaxUpstreamAttempts: 2, UpstreamHandshakeTimeout: 250 * time.Millisecond, UpstreamTotalTimeout: 2 * time.Second, OnEndpointResult: func(_ string, _ time.Time, success bool) bool {
		if !success {
			transportFailures.Add(1)
		}
		return false
	}}
	w := httptest.NewRecorder()
	m.Dump(w, httptest.NewRequest("GET", target.URL, nil))
	s := m.RequestDiagnostics(time.Now()).Recent
	if w.Code != 502 || calls.Load() != 2 || s.Failures["handshake_timeout"] != 1 || s.Failures["tls"] != 1 || transportFailures.Load() != 1 || s.Exhausted != 1 || s.BudgetExpired != 0 {
		t.Fatalf("status=%d calls=%d failures=%d metrics=%+v", w.Code, calls.Load(), transportFailures.Load(), s)
	}
}

func TestFragmentedSOCKS4ReplyAndTargetRejection(t *testing.T) {
	for _, code := range []byte{90, 91} {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer listener.Close()
		done := make(chan error, 1)
		go func() {
			conn, err := listener.Accept()
			if err != nil {
				done <- err
				return
			}
			defer conn.Close()
			conn.SetDeadline(time.Now().Add(time.Second))
			greeting := make([]byte, 9)
			_, err = io.ReadFull(conn, greeting)
			if err == nil {
				_, err = conn.Write([]byte{0})
			}
			if err == nil {
				time.Sleep(10 * time.Millisecond)
				_, err = conn.Write([]byte{code, 0, 0, 0, 0, 0, 0})
			}
			done <- err
		}()
		m := &MITM{}
		p := &url.URL{Scheme: "socks4", Host: listener.Addr().String()}
		conn, err := m.dialTunnel(context.Background(), p, "tcp", "192.0.2.1:443")
		if conn != nil {
			conn.Close()
		}
		if code == 90 && (err != nil || conn == nil) {
			t.Fatalf("fragmented reply: %v", err)
		}
		if code == 91 {
			reason, trip := failureReason(err)
			if conn != nil || reason != "target_rejected" || trip {
				t.Fatalf("rejected destination: %s %v %v", reason, trip, err)
			}
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
}

func TestClientCancelDoesNotTripEndpoint(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { cancel(); <-r.Context().Done() }))
	defer server.Close()
	scheduler, calls := sequenceScheduler(server.URL, "http://127.0.0.1:1")
	m := &MITM{Scheduler: scheduler, OnEndpointResult: func(string, time.Time, bool) bool { t.Error("endpoint penalized"); return true }, OnProxyTargetFailure: func(string, string) { t.Error("target penalized") }}
	m.serve(httptest.NewRecorder(), httptest.NewRequestWithContext(ctx, "CONNECT", "target.test:443", nil))
	s := m.RequestDiagnostics(time.Now()).All
	if calls.Load() != 1 || s.BudgetExpired != 0 || s.Failures["client_canceled"] != 1 || s.EndpointTrips != 0 || s.Completed != 1 {
		t.Fatalf("calls=%d %+v", calls.Load(), s)
	}
	m.serve(httptest.NewRecorder(), httptest.NewRequestWithContext(ctx, "GET", "http://target.test", nil))
	if calls.Load() != 1 || m.RequestDiagnostics(time.Now()).All.Failures["client_canceled"] != 2 {
		t.Fatal("already canceled request reached scheduler")
	}
}

func TestTunnelSurvivesSetupBudget(t *testing.T) {
	echo, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer echo.Close()
	go func() {
		conn, err := echo.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		conn.SetDeadline(time.Now().Add(3 * time.Second))
		io.Copy(conn, conn)
	}()
	upstream := newConnectProxy(t)
	defer upstream.Close()
	scheduler, _ := sequenceScheduler(upstream.URL)
	m := &MITM{Scheduler: scheduler, UpstreamTotalTimeout: 150 * time.Millisecond}
	proxy := httptest.NewServer(http.HandlerFunc(m.serve))
	defer proxy.Close()
	client, err := net.Dial("tcp", proxy.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	client.SetDeadline(time.Now().Add(2 * time.Second))
	fmt.Fprintf(client, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", echo.Addr(), echo.Addr())
	br := bufio.NewReader(client)
	resp, err := http.ReadResponse(br, &http.Request{Method: "CONNECT"})
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("CONNECT: %v %v", resp, err)
	}
	time.Sleep(220 * time.Millisecond)
	if _, err = client.Write([]byte("alive")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 5)
	if _, err = io.ReadFull(br, buf); err != nil || string(buf) != "alive" {
		t.Fatalf("tunnel ended early: %q, %v", buf, err)
	}
	s := m.RequestDiagnostics(time.Now()).All
	if s.Tunnels != 1 || s.SuccessByAttempt[0] != 1 || s.HTTPResponses != 0 || s.BudgetExpired != 0 || s.P99 > 170 {
		t.Fatalf("unexpected setup stats: %+v", s)
	}
}

func TestAttemptFailureAttribution(t *testing.T) {
	for _, tc := range []struct {
		err      error
		reason   string
		endpoint bool
	}{
		{&proxyTCPError{cause: syscall.ECONNREFUSED}, "connect_refused", true},
		{&net.OpError{Op: "proxyconnect", Err: &proxyTCPError{cause: context.DeadlineExceeded}}, "connect_timeout", true},
		{fmt.Errorf("%w: %w", errProxyHandshake, context.DeadlineExceeded), "handshake_timeout", true},
		{fmt.Errorf("%w: %w", errProxyHandshake, io.EOF), "handshake_error", true},
		{&ProxyConnectError{StatusCode: 403}, "connect_rejected", false},
		{errTargetRejected, "target_rejected", false}, {errTLSHandshake, "tls", false}, {context.DeadlineExceeded, "response_timeout", false},
	} {
		reason, endpoint := failureReason(tc.err)
		if reason != tc.reason || endpoint != tc.endpoint {
			t.Errorf("%v = %s/%v", tc.err, reason, endpoint)
		}
	}
	scheduler, calls := sequenceScheduler("http://127.0.0.1:80", "http://127.0.0.1:80")
	m := &MITM{Scheduler: scheduler, OnEndpointResult: func(_ string, _ time.Time, success bool) bool { return !success }}
	req, o, finish := m.beginRequest(httptest.NewRequest("GET", "http://target.test/", nil), false)
	_, _, err := m.tryUpstreams(req, o, func(*url.URL, *dialTiming) error { return &proxyTCPError{cause: syscall.ECONNREFUSED} })
	finish()
	s := m.RequestDiagnostics(time.Now()).All
	if err == nil || calls.Load() != 3 || s.Failures["connect_refused"] != 1 || s.Failures["schedule"] != 1 || s.EndpointTrips != 1 || s.Exhausted != 0 {
		t.Fatalf("%v calls=%d stats=%+v", err, calls.Load(), s)
	}
}

func TestRequestWindowPercentilesAndConcurrency(t *testing.T) {
	m := &MITM{}
	now := time.Unix(36000, 0)
	for i := 1; i <= 100; i++ {
		m.metrics.record(requestObservation{started: now.Add(-time.Duration(i) * time.Millisecond), attempts: 2, success: true, status: 404, failures: []string{"connect_refused"}}, now)
	}
	s := m.RequestDiagnostics(now.Add(59*time.Minute + 59*time.Second)).Recent
	if s.P50 < 50 || s.P50 > 54 || s.P95 < 95 || s.P95 > 101 || s.P99 < 99 || s.P99 > 105 || s.Completed != 100 || s.HTTP4xx != 100 || s.SuccessByAttempt[1] != 100 {
		t.Fatalf("percentiles %+v", s)
	}
	s.Failures["connect_refused"] = 0
	later := now.Add(time.Hour)
	if r := m.RequestDiagnostics(later); r.Recent.Completed != 0 || r.Recent.P99 != 0 || r.All.Failures["connect_refused"] != 100 {
		t.Fatalf("window/snapshot ownership %+v", r)
	}
	var group sync.WaitGroup
	for range 20 {
		group.Go(func() {
			for range 50 {
				m.metrics.record(requestObservation{started: later.Add(-time.Millisecond), exhausted: true, failures: []string{"handshake_error"}}, later)
				_ = m.RequestDiagnostics(later)
			}
		})
	}
	group.Wait()
	got := m.RequestDiagnostics(later)
	if got.All.Completed != 1100 || got.Recent.Completed != 1000 || got.Recent.Exhausted != 1000 || got.Recent.Failures["handshake_error"] != 1000 || got.Recent.P50 != 1 || got.Recent.Succeeded != 0 {
		t.Fatalf("concurrent totals %+v", got)
	}
}
