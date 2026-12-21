package mitm

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"syscall"
	"time"

	"github.com/naiba/proxyinabox/routing"
)

var (
	errTotalBudget    = errors.New("upstream time budget exhausted")
	errTLSHandshake   = errors.New("TLS handshake")
	errProxyHandshake = errors.New("proxy handshake")
	errTargetRejected = errors.New("target rejected")
	errInvalidProxy   = errors.New("invalid proxy URL")
)

func supportedProxyScheme(scheme string) bool {
	switch scheme {
	case "http", "https", "socks4", "socks5", "socks5h":
		return true
	}
	return false
}

func (m *MITM) upstreamTotalTimeout() time.Duration {
	return positiveDuration(m.UpstreamTotalTimeout, 20*time.Second)
}

func (m *MITM) beginRequest(r *http.Request, tunnel bool) (*http.Request, *requestObservation, func()) {
	GlobalRequestStats.TotalRequests.Add(1)
	o := &requestObservation{started: time.Now(), tunnel: tunnel, stage: "schedule"}
	ctx, cancel := context.WithTimeoutCause(r.Context(), m.upstreamTotalTimeout(), errTotalBudget)
	return r.WithContext(ctx), o, func() {
		defer cancel()
		if o.success {
			GlobalRequestStats.SuccessRequests.Add(1)
		} else {
			GlobalRequestStats.FailedRequests.Add(1)
			o.interrupted(ctx)
		}
		m.metrics.record(*o, time.Now())
	}
}

// Keep the original dial error: net/http and SOCKS may wrap it in another
// net.OpError whose Timeout method cannot see through arbitrary wrappers.
type proxyTCPError struct{ cause error }

func (e *proxyTCPError) Error() string { return "connect to upstream proxy: " + e.cause.Error() }
func (e *proxyTCPError) Unwrap() error { return e.cause }

// The second result is true only for transport failures attributable to the
// proxy endpoint. A rejected destination must not evict a working exit.
func failureReason(err error) (string, bool) {
	var netErr net.Error
	var tcp *proxyTCPError
	var connect *ProxyConnectError
	var cert *tls.CertificateVerificationError
	var authority x509.UnknownAuthorityError
	var record tls.RecordHeaderError
	var alert tls.AlertError
	switch {
	case errors.Is(err, errInvalidProxy):
		return "invalid_proxy", false
	case errors.As(err, &tcp):
		switch {
		case errors.Is(tcp.cause, syscall.ECONNREFUSED):
			return "connect_refused", true
		case errors.As(tcp.cause, &netErr) && netErr.Timeout():
			return "connect_timeout", true
		default:
			return "connect_error", true
		}
	case errors.As(err, &connect):
		if connect.StatusCode == http.StatusProxyAuthRequired {
			return "proxy_auth", false
		}
		return "connect_rejected", false
	case errors.Is(err, errTargetRejected):
		return "target_rejected", false
	case errors.Is(err, errProxyHandshake):
		if errors.As(err, &netErr) && netErr.Timeout() {
			return "handshake_timeout", true
		}
		return "handshake_error", true
	case errors.Is(err, errTLSHandshake) || errors.As(err, &cert) || errors.As(err, &authority) || errors.As(err, &record) || errors.As(err, &alert):
		return "tls", false
	case errors.As(err, &netErr) && netErr.Timeout():
		return "response_timeout", false
	case errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF):
		return "response_eof", false
	default:
		return "upstream_error", false
	}
}

func (o *requestObservation) interrupted(ctx context.Context) bool {
	if o.budgetExpired || o.cancelStage != "" {
		return true
	}
	if ctx.Err() == nil {
		return false
	}
	if errors.Is(context.Cause(ctx), errTotalBudget) {
		o.budgetExpired = true
		o.failures = append(o.failures, "total_timeout")
	} else {
		o.cancelStage = o.stage
		if o.cancelStage == "" {
			o.cancelStage = "unknown"
		}
		o.cancelAfter = time.Since(o.started)
		o.failures = append(o.failures, "client_canceled")
	}
	return true
}

// Callback implementations may be waiting on a mutex or SQLite. Bound both
// the caller's wait and the number of callbacks that can outlive a request.
// Keep scheduling independent of stalled database writes.
var scheduleSlots = make(chan struct{}, 128)
var feedbackSlots = make(chan struct{}, 128)

func reportWithinBudget(ctx context.Context, fn func() bool) (bool, error) {
	select {
	case feedbackSlots <- struct{}{}:
	case <-ctx.Done():
		return false, context.Cause(ctx)
	}
	result := make(chan bool, 1)
	go func() {
		defer func() { <-feedbackSlots }()
		if ctx.Err() == nil {
			result <- fn()
		}
	}()
	select {
	case value := <-result:
		return value, context.Cause(ctx)
	case <-ctx.Done():
		return false, context.Cause(ctx)
	}
}

type scheduledExit struct {
	lease routing.Lease
	err   error
}

// Only one selection may be pending per request. It owns tried until it
// returns. A speculative selection cannot block delivery of an earlier dial.
func (m *MITM) selectExit(ctx context.Context, r *http.Request, tried map[string]struct{}) <-chan scheduledExit {
	snapshot := r.Clone(ctx)
	snapshot.Body = nil
	// Unbuffered ownership transfer: a late selection must release its slot
	// if a faster handshake has already won or the request was canceled.
	selected := make(chan scheduledExit)
	go func() {
		select {
		case scheduleSlots <- struct{}{}:
			defer func() { <-scheduleSlots }()
		case <-ctx.Done():
			return
		}
		lease, err := m.nextProxy(snapshot, tried)
		select {
		case selected <- scheduledExit{lease, err}:
		case <-ctx.Done():
			lease.Done()
		}
	}()
	return selected
}

func (m *MITM) schedule(r *http.Request, o *requestObservation, tried map[string]struct{}) (routing.Lease, error) {
	o.stage = "schedule"
	if o.interrupted(r.Context()) {
		return routing.Lease{}, context.Cause(r.Context())
	}
	select {
	case exit := <-m.selectExit(r.Context(), r, tried):
		if o.interrupted(r.Context()) {
			exit.lease.Done()
			return routing.Lease{}, context.Cause(r.Context())
		}
		if exit.err != nil {
			o.failures = append(o.failures, "schedule")
		}
		return exit.lease, exit.err
	case <-r.Context().Done():
		o.interrupted(r.Context())
		return routing.Lease{}, context.Cause(r.Context())
	}
}

// Only completed, non-canceled attempts affect the endpoint. A hedged loser
// never reaches this path. Callbacks never mutate a finished observation.
func (m *MITM) feedback(r *http.Request, o *requestObservation, lease routing.Lease, result routing.Result, attemptErr error) error {
	if o.interrupted(r.Context()) {
		return context.Cause(r.Context())
	}
	o.stage = "feedback"
	reason, endpoint := "", false
	if attemptErr != nil {
		reason, endpoint = failureReason(attemptErr)
		o.failures = append(o.failures, reason)
	} else if lease.Report == nil && m.OnEndpointResult == nil {
		return nil
	}
	target := r.Host
	result.Success = attemptErr == nil
	opened, err := reportWithinBudget(r.Context(), func() bool {
		if !result.Success {
			m.reportTargetFailure(lease.URI, target)
			if reason == "proxy_auth" && m.OnProxyFailure != nil {
				m.OnProxyFailure(lease.URI)
			}
			if !endpoint {
				return false
			}
		}
		if lease.Report != nil {
			return lease.Report(result)
		}
		return m.OnEndpointResult != nil && m.OnEndpointResult(lease.URI, result.Started, result.Success)
	})
	if opened {
		o.endpointTrips++
	}
	if o.interrupted(r.Context()) {
		return context.Cause(r.Context())
	}
	return err
}

// tryUpstreams stops before any downstream response is committed. The caller
// owns the winning connection/response and accounts for its final outcome.
func (m *MITM) tryUpstreams(r *http.Request, o *requestObservation, attempt func(*url.URL, *dialTiming) error) (string, routing.Lease, error) {
	limit := m.upstreamAttemptLimit()
	if !o.tunnel && !isSafeToRetry(r) {
		limit = 1
	}
	tried := make(map[string]struct{}, limit)
	var last error
	for o.attempts < limit {
		lease, err := m.schedule(r, o, tried)
		if err != nil {
			return "", routing.Lease{}, errors.Join(last, err)
		}
		o.attempts++
		started := time.Now()
		var timing dialTiming
		p, err := url.Parse(lease.URI)
		if err != nil || p.Hostname() == "" || !supportedProxyScheme(p.Scheme) {
			err = errInvalidProxy
		} else {
			stats := GlobalUpstreamStats.Get(p.Scheme)
			stats.TotalRequests.Add(1)
			o.stage = "http_upstream"
			err = attempt(p, &timing)
			if err == nil {
				if feedbackErr := m.feedback(r, o, lease, timing.result(started), nil); feedbackErr != nil {
					stats.FailedRequests.Add(1)
					lease.Done()
					return "", routing.Lease{}, feedbackErr
				}
				return p.Scheme, lease, nil
			}
			stats.FailedRequests.Add(1)
		}
		lease.Done()
		if feedbackErr := m.feedback(r, o, lease, timing.result(started), err); feedbackErr != nil {
			return "", routing.Lease{}, feedbackErr
		}
		last = err
	}
	o.exhausted = limit > 1
	return "", routing.Lease{}, fmt.Errorf("upstream failed after %d attempt(s): %w", o.attempts, last)
}
