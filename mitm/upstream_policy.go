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
	o := &requestObservation{started: time.Now(), tunnel: tunnel}
	ctx, cancel := context.WithTimeoutCause(r.Context(), m.upstreamTotalTimeout(), errTotalBudget)
	return r.WithContext(ctx), o, func() {
		defer cancel()
		if o.success {
			GlobalRequestStats.SuccessRequests.Add(1)
		} else {
			GlobalRequestStats.FailedRequests.Add(1)
			if errors.Is(context.Cause(ctx), errTotalBudget) {
				o.budgetExpired = true
			}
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
	if ctx.Err() == nil {
		return false
	}
	if errors.Is(context.Cause(ctx), errTotalBudget) {
		o.budgetExpired = true
		o.failures = append(o.failures, "total_timeout")
	} else {
		o.failures = append(o.failures, "client_canceled")
	}
	return true
}

// tryUpstreams stops before any downstream response is committed. The caller
// owns the winning connection/response and accounts for its final outcome.
func (m *MITM) tryUpstreams(r *http.Request, o *requestObservation, attempt func(*url.URL) error) (string, error) {
	limit := m.upstreamAttemptLimit()
	if !o.tunnel && !isSafeToRetry(r) {
		limit = 1
	}
	tried := make(map[string]struct{}, limit)
	var last error
	for o.attempts < limit {
		if o.interrupted(r.Context()) {
			return "", context.Cause(r.Context())
		}
		uri, err := m.nextProxy(r, tried)
		if o.interrupted(r.Context()) {
			return "", context.Cause(r.Context())
		}
		if err != nil {
			o.failures = append(o.failures, "schedule")
			return "", errors.Join(last, err)
		}
		o.attempts++
		started := time.Now()
		p, err := url.Parse(uri)
		if err != nil || p.Hostname() == "" || !supportedProxyScheme(p.Scheme) {
			err = errInvalidProxy
		} else {
			stats := GlobalUpstreamStats.Get(p.Scheme)
			stats.TotalRequests.Add(1)
			err = attempt(p)
			if err == nil {
				if m.OnEndpointResult != nil {
					m.OnEndpointResult(uri, started, true)
				}
				return p.Scheme, nil
			}
			stats.FailedRequests.Add(1)
		}
		if o.interrupted(r.Context()) {
			return "", context.Cause(r.Context())
		}
		reason, endpoint := failureReason(err)
		o.failures = append(o.failures, reason)
		if reason == "proxy_auth" && m.OnProxyFailure != nil {
			m.OnProxyFailure(uri)
		}
		if endpoint && m.OnEndpointResult != nil && m.OnEndpointResult(uri, started, false) {
			o.endpointTrips++
		}
		m.reportTargetFailure(uri, r.Host)
		last = err
	}
	o.exhausted = limit > 1
	return "", fmt.Errorf("upstream failed after %d attempt(s): %w", o.attempts, last)
}
