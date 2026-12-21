package mitm

import (
	"compress/gzip"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/http/httputil"
	"net/url"
	"sync/atomic"
	"time"
)

// Dump forwards one HTTP request, including decrypted requests in MITM mode.
func (m *MITM) Dump(w http.ResponseWriter, r *http.Request) {
	r, observation, finish := m.beginRequest(r, false)
	defer finish()
	controller := http.NewResponseController(w)
	deadline, _ := r.Context().Deadline()
	if r.Body != nil && r.Body != http.NoBody {
		if controller.SetReadDeadline(deadline) == nil {
			defer controller.SetReadDeadline(time.Time{})
		}
	}
	if m.Print {
		// Header-only inspection never consumes a non-replayable upload.
		dump, _ := httputil.DumpRequestOut(r, false)
		fmt.Println("[MITM] REQUEST-DUMP", string(dump))
	}
	var response *http.Response
	protocol, lease, err := m.tryUpstreams(r, observation, func(p *url.URL, timing *dialTiming) error {
		var requestErr error
		response, requestErr = m.doRequestThroughProxy(r, p, timing)
		if requestErr != nil {
			return requestErr
		}
		if response.StatusCode == http.StatusProxyAuthRequired {
			response.Body.Close()
			authErr := &ProxyConnectError{StatusCode: response.StatusCode, Status: response.Status}
			response = nil
			return authErr
		}
		return nil
	})
	if err != nil {
		if response != nil {
			response.Body.Close()
		}
		badGateWay(w, "Upstream request failed")
		return
	}
	defer lease.Done()
	defer response.Body.Close()
	observation.stage = "http_body"
	stats := GlobalUpstreamStats.Get(protocol)
	if m.Print {
		dump, _ := httputil.DumpResponse(response, false)
		fmt.Println("[MITM] RESPONSE-DUMP", string(dump))
	}
	var body []byte
	if response.Header.Get("Content-Encoding") == "gzip" && r.Method != http.MethodHead {
		response.Header.Del("Content-Encoding")
		response.Header.Del("Content-Length")
		body, err = gzipDecompression(response.Body)
	} else {
		body, err = io.ReadAll(response.Body)
	}
	if err != nil || r.Context().Err() != nil {
		stats.FailedRequests.Add(1)
		if !observation.interrupted(r.Context()) {
			reason, _ := failureReason(err)
			if reason == "upstream_error" {
				reason = "response_body"
			}
			observation.failures = append(observation.failures, reason)
		}
		badGateWay(w, "Upstream response incomplete")
		return
	}
	observation.stage = "client_write"
	if controller.SetWriteDeadline(deadline) == nil {
		defer controller.SetWriteDeadline(time.Time{})
	}
	copyResponseHeader(response, w)
	w.WriteHeader(response.StatusCode)
	n, err := w.Write(body)
	if err != nil {
		stats.FailedRequests.Add(1)
		observation.failures = append(observation.failures, "client_write")
		return
	}
	observation.status = response.StatusCode
	observation.success = true
	stats.SuccessRequests.Add(1)
	transferred := int64(n) + max(0, r.ContentLength)
	GlobalRequestStats.BytesTransferred.Add(transferred)
	stats.BytesTransferred.Add(transferred)
}

func isSafeToRetry(req *http.Request) bool {
	if req.Body != nil && req.Body != http.NoBody {
		return false
	}
	switch req.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions, http.MethodTrace:
		return true
	default:
		return false
	}
}

type attemptBody struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (b *attemptBody) Close() error {
	b.cancel()
	return b.ReadCloser.Close()
}

func (m *MITM) doRequestThroughProxy(clientRequest *http.Request, p *url.URL, timing *dialTiming) (*http.Response, error) {
	// Transport can detach its dial context from a canceled request to reuse a
	// connection. This single-use transport must instead stop with its attempt.
	ctx, cancel := context.WithTimeout(clientRequest.Context(), m.upstreamRequestTimeout())
	var tlsFailed, negotiatingConnect atomic.Bool
	trace := &httptrace.ClientTrace{TLSHandshakeDone: func(_ tls.ConnectionState, err error) { tlsFailed.Store(err != nil) }}
	request := clientRequest.Clone(httptrace.WithClientTrace(ctx, trace))
	request.RequestURI = ""
	transport := &http.Transport{
		DisableKeepAlives:     true,
		TLSHandshakeTimeout:   m.upstreamHandshakeTimeout(),
		ResponseHeaderTimeout: m.upstreamResponseHeaderTimeout(),
		ExpectContinueTimeout: time.Second,
	}
	if p.Scheme == "http" || p.Scheme == "https" {
		transport.Proxy = http.ProxyURL(p)
		// A decrypted HTTPS request can require an additional upstream
		// CONNECT. Bound that negotiation separately from response headers.
		var proxyConn net.Conn
		var connectStarted time.Time
		transport.DialContext = func(_ context.Context, network, addr string) (net.Conn, error) {
			conn, err := timing.connect(ctx, network, addr, m.upstreamConnectTimeout())
			if err != nil {
				return nil, err
			}
			context.AfterFunc(ctx, func() { conn.Close() })
			if request.URL.Scheme == "https" {
				proxyConn = conn
				connectStarted = time.Now()
				negotiatingConnect.Store(true)
				if err := conn.SetDeadline(time.Now().Add(m.upstreamHandshakeTimeout())); err != nil {
					conn.Close()
					return nil, err
				}
			}
			return conn, nil
		}
		transport.OnProxyConnectResponse = func(_ context.Context, _ *url.URL, _ *http.Request, resp *http.Response) error {
			timing.handshake.Store(int64(time.Since(connectStarted)))
			negotiatingConnect.Store(false)
			if resp.StatusCode != http.StatusOK {
				return &ProxyConnectError{StatusCode: resp.StatusCode, Status: resp.Status}
			}
			return proxyConn.SetDeadline(time.Time{})
		}
	} else {
		transport.DialContext = func(_ context.Context, network, addr string) (net.Conn, error) {
			return m.dialTunnelTimed(ctx, p, network, addr, timing)
		}
	}
	response, err := transport.RoundTrip(request)
	if err != nil {
		cancel()
		if tlsFailed.Load() {
			return nil, fmt.Errorf("%w: %w", errTLSHandshake, err)
		}
		if negotiatingConnect.Load() {
			return nil, fmt.Errorf("%w: %w", errProxyHandshake, err)
		}
		return nil, err
	}
	response.Body = &attemptBody{ReadCloser: response.Body, cancel: cancel}
	return response, nil
}

func copyResponseHeader(r *http.Response, c http.ResponseWriter) {
	for k, v := range r.Header {
		c.Header()[k] = append([]string(nil), v...)
	}
}

func gzipDecompression(r io.Reader) ([]byte, error) {
	reader, err := gzip.NewReader(r)
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	return io.ReadAll(reader)
}
