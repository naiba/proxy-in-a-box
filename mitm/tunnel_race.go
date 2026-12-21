package mitm

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/url"
	"sync/atomic"
	"time"
)

func (m *MITM) hedgeDelay() time.Duration {
	if m.UpstreamHedgeDelay < 0 {
		return 0
	}
	return positiveDuration(m.UpstreamHedgeDelay, 600*time.Millisecond)
}

type tunnelAttempt struct {
	uri         string
	proxy       *url.URL
	number      int
	started     time.Time
	handshaking atomic.Bool
	hedged      bool
}

type tunnelResult struct {
	attempt *tunnelAttempt
	conn    net.Conn
	err     error
}

// No request bytes pass through this worker. The unbuffered handoff transfers
// ownership of exactly one socket. Even a simultaneous late success is closed.
func (m *MITM) establish(ctx context.Context, a *tunnelAttempt, target string, results chan<- tunnelResult) {
	conn, err := m.dialTunnelWithPhase(ctx, a.proxy, "tcp", target, &a.handshaking)
	select {
	case results <- tunnelResult{a, conn, err}:
	case <-ctx.Done():
		if conn != nil {
			conn.Close()
		}
	}
}

func dialStage(active map[*tunnelAttempt]struct{}) string {
	if len(active) == 0 {
		return "schedule"
	}
	for a := range active {
		if a.handshaking.Load() {
			return "proxy_handshake"
		}
	}
	return "tcp_connect"
}

// Race only CONNECT setup. At most two distinct exits can be negotiating,
// and every launch consumes one of the normal attempts. A failed scheduler
// must not discard an earlier attempt that can still succeed.
func (m *MITM) connectTunnel(r *http.Request, o *requestObservation, target string) (net.Conn, string, error) {
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	limit, delay := m.upstreamAttemptLimit(), m.hedgeDelay()
	tried := make(map[string]struct{}, limit)
	active := make(map[*tunnelAttempt]struct{}, 2)
	results := make(chan tunnelResult)
	var timer *time.Timer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	canSchedule := true
	var selected <-chan scheduledExit
	for {
		if len(active) == 0 && selected == nil {
			if !canSchedule || o.attempts == limit {
				o.exhausted = limit > 1 && o.attempts == limit
				return nil, "", errors.New("no upstream tunnel established")
			}
			selected = m.selectExit(ctx, r, tried)
		}
		var hedge <-chan time.Time
		if delay > 0 && len(active) == 1 && selected == nil && canSchedule && o.attempts < limit {
			for pending := range active {
				wait := time.Until(pending.started.Add(delay))
				if timer == nil {
					timer = time.NewTimer(wait)
				} else {
					timer.Reset(wait)
				}
				hedge = timer.C
			}
		}
		select {
		case <-r.Context().Done():
			o.stage = dialStage(active)
			o.interrupted(r.Context())
			return nil, "", context.Cause(r.Context())
		case <-hedge:
			selected = m.selectExit(ctx, r, tried)
		case exit := <-selected:
			selected = nil
			o.stage = dialStage(active)
			if o.interrupted(r.Context()) {
				return nil, "", context.Cause(r.Context())
			}
			if exit.err != nil {
				canSchedule = false
				o.failures = append(o.failures, "schedule")
				continue
			}
			o.attempts++
			p, err := url.Parse(exit.uri)
			if err != nil || p.Hostname() == "" || !supportedProxyScheme(p.Scheme) {
				o.failures = append(o.failures, "invalid_proxy")
				continue
			}
			a := &tunnelAttempt{uri: exit.uri, proxy: p, started: time.Now(), number: o.attempts, hedged: len(active) > 0}
			if a.hedged {
				o.hedges++
			}
			active[a] = struct{}{}
			go m.establish(ctx, a, target, results)
		case result := <-results:
			a := result.attempt
			o.stage = dialStage(active)
			delete(active, a)
			if o.interrupted(r.Context()) {
				if result.conn != nil {
					result.conn.Close()
				}
				return nil, "", context.Cause(r.Context())
			}
			// Per-protocol totals count resolved attempts, not canceled races.
			stats := GlobalUpstreamStats.Get(a.proxy.Scheme)
			stats.TotalRequests.Add(1)
			if result.err == nil {
				cancel()
				o.winningAttempt = a.number
				o.hedgeWon = a.hedged
			}
			err := m.feedback(r, o, a.uri, a.started, result.err)
			if err != nil {
				stats.FailedRequests.Add(1)
				if result.conn != nil {
					result.conn.Close()
				}
				return nil, "", err
			}
			if result.err == nil {
				return result.conn, a.proxy.Scheme, nil
			}
			stats.FailedRequests.Add(1)
		}
	}
}
