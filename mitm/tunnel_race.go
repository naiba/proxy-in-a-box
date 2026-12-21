package mitm

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/naiba/proxyinabox/routing"
)

func (m *MITM) hedgeDelay() time.Duration {
	if m.UpstreamHedgeDelay < 0 {
		return 0
	}
	return positiveDuration(m.UpstreamHedgeDelay, 600*time.Millisecond)
}

// An explicitly configured delay remains fixed (negative disables hedging).
func (m *MITM) hedgeDelayFor(tier routing.Tier) time.Duration {
	if m.UpstreamHedgeDelay != 0 {
		return m.hedgeDelay()
	}
	switch tier {
	case routing.Preferred:
		return 550 * time.Millisecond
	case routing.Regular:
		return 350 * time.Millisecond
	case routing.Exploration, routing.Degraded:
		return 250 * time.Millisecond
	default:
		return m.hedgeDelay()
	}
}

// A CONNECT request ends before its tunnel does. Transfer the reservation to
// the live socket rather than releasing it when the handler returns.
type leasedTunnel struct {
	net.Conn
	release func()
}

func (c *leasedTunnel) Close() error {
	err := c.Conn.Close()
	c.release()
	return err
}

type tunnelAttempt struct {
	lease   routing.Lease
	proxy   *url.URL
	number  int
	started time.Time
	timing  dialTiming
	hedged  bool
}

type tunnelResult struct {
	attempt *tunnelAttempt
	conn    net.Conn
	err     error
}

// No request bytes pass through this worker. The unbuffered handoff transfers
// ownership of exactly one socket. Even a simultaneous late success is closed.
func (m *MITM) establish(ctx context.Context, a *tunnelAttempt, target string, results chan<- tunnelResult) {
	conn, err := m.dialTunnelTimed(ctx, a.proxy, "tcp", target, &a.timing)
	if err != nil {
		a.lease.Done()
	} else if a.lease.Release != nil {
		conn = &leasedTunnel{Conn: conn, release: sync.OnceFunc(a.lease.Release)}
	}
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
		if a.timing.tcp.Load() > 0 {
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
	limit := m.upstreamAttemptLimit()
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
		if len(active) == 1 && selected == nil && canSchedule && o.attempts < limit {
			for pending := range active {
				delay := m.hedgeDelayFor(pending.lease.Tier)
				if delay <= 0 {
					break
				}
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
				exit.lease.Done()
				return nil, "", context.Cause(r.Context())
			}
			if exit.err != nil {
				canSchedule = false
				o.failures = append(o.failures, "schedule")
				continue
			}
			o.attempts++
			p, err := url.Parse(exit.lease.URI)
			if err != nil || p.Hostname() == "" || !supportedProxyScheme(p.Scheme) {
				exit.lease.Done()
				o.failures = append(o.failures, "invalid_proxy")
				continue
			}
			a := &tunnelAttempt{lease: exit.lease, proxy: p, started: time.Now(), number: o.attempts, hedged: len(active) > 0}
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
			err := m.feedback(r, o, a.lease, a.timing.result(a.started), result.err)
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
