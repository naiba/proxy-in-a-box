package service

import (
	"math"
	"math/rand/v2"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/naiba/proxyinabox"
	"github.com/naiba/proxyinabox/routing"
)

const (
	maxEndpointConnections = 3
	maxStartsPerWindow     = 4
	endpointWindow         = 3 * time.Second
	evidenceHalfLife       = 30 * time.Minute
	historyLifetime        = 2 * time.Hour
	failureDemotion        = 10 * time.Minute
)

// Business evidence lives outside proxyEntry so a successful routine check
// cannot erase a transport failure. All fields are guarded by proxies.l.
type endpointHistory struct {
	active                       int
	starts                       [maxStartsPerWindow]time.Time
	nextStart                    int
	lastUsed, updated, withdrawn time.Time
	wins, losses                 float64
	tcp, handshake               time.Duration
	lastSuccess, lastFailure     time.Time
	targets                      [8]targetSuccess
	nextTarget                   int
}

type targetSuccess struct {
	host string
	at   time.Time
}

func (h *endpointHistory) decay(now time.Time) float64 {
	age := now.Sub(h.updated)
	if age >= historyLifetime {
		return 0
	}
	return math.Exp2(-float64(max(age, 0)) / float64(evidenceHalfLife))
}

func (h *endpointHistory) observe(target string, result routing.Result, now time.Time) {
	// Bound the influence of both old and high-volume history. Each new
	// observation discounts prior samples in addition to time decay.
	keep := h.decay(now) * 0.875
	h.wins *= keep
	h.losses *= keep
	h.updated = now
	if !result.Success {
		h.losses++
		h.lastFailure = now
		return
	}
	h.lastSuccess = now
	h.lastFailure = time.Time{}
	if result.TCP > 0 {
		weight := min(h.wins, 3)
		h.tcp = time.Duration((float64(h.tcp)*weight + float64(result.TCP)) / (weight + 1))
		h.handshake = time.Duration((float64(h.handshake)*weight + float64(result.Handshake)) / (weight + 1))
	}
	h.wins++
	if target == "" || len(target) > 512 {
		return
	}
	for i, t := range h.targets {
		if t.host == target {
			h.targets[i].at = now
			return
		}
	}
	h.targets[h.nextTarget] = targetSuccess{strings.Clone(target), now}
	h.nextTarget = (h.nextTarget + 1) % len(h.targets)
}

// Removal invalidates positive evidence, not reservations, recent starts or
// negative history. Recovered endpoints have to earn preference again.
func (h *endpointHistory) withdraw(now time.Time) {
	h.withdrawn = now
	h.wins = 0
	h.tcp, h.handshake = 0, 0
	h.targets = [8]targetSuccess{}
}

func (h *endpointHistory) tier(now time.Time) routing.Tier {
	if h == nil || h.updated.IsZero() {
		return routing.Exploration
	}
	if !h.lastFailure.IsZero() && now.Sub(h.lastFailure) < failureDemotion {
		return routing.Degraded
	}
	wins := h.wins * h.decay(now)
	if wins < 0.25 {
		return routing.Exploration
	}
	// 2.3 effective wins requires at least three successful observations.
	if wins >= 2.3 && h.wins >= 4*h.losses && h.tcp > 0 && h.tcp+h.handshake <= 1200*time.Millisecond && now.Sub(h.lastSuccess) < evidenceHalfLife {
		return routing.Preferred
	}
	return routing.Regular
}

func (h *endpointHistory) full(now time.Time) bool {
	return h != nil && (h.active >= maxEndpointConnections || now.Sub(h.starts[h.nextStart]) < endpointWindow)
}

// Within a tier, favor a proven route to this target and low setup latency.
// Prefer idle endpoints, with jitter to spread ties across comparable exits.
func (h *endpointHistory) rank(tier routing.Tier, target string, now time.Time) float64 {
	if h == nil {
		return 0
	}
	score := -float64(h.active)
	if tier == routing.Exploration {
		return score
	}
	if h.wins+h.losses > 0 {
		score += h.wins / (h.wins + h.losses)
	}
	score -= min(1, float64(h.tcp+h.handshake)/float64(2*time.Second))
	for _, t := range h.targets {
		if t.host == target && now.Sub(t.at) < evidenceHalfLife {
			score += 1
			break
		}
	}
	return score
}

// EndpointRouting excludes target names. Setup time is a weighted mean of
// successful business dials, never the independent verifier's probe delay.
type EndpointRouting struct {
	Tier    routing.Tier `json:"routing_tier"`
	Active  int          `json:"active_connections"`
	SetupMS *int64       `json:"business_setup_ms"`
}

type RoutedProxy struct {
	proxyinabox.Proxy
	EndpointRouting
}

func (c *MemCache) RoutedProxies() []RoutedProxy {
	c.proxies.l.Lock()
	defer c.proxies.l.Unlock()
	now := time.Now()
	proxies := make([]RoutedProxy, 0, len(c.proxies.pl))
	for _, entry := range c.proxies.pl {
		if entry.quarantining {
			continue
		}
		h := c.business.history[entry.uri]
		state := EndpointRouting{Tier: h.tier(now)}
		if h != nil {
			state.Active = h.active
			if h.tcp > 0 && now.Sub(h.lastSuccess) < historyLifetime {
				ms := max(1, (h.tcp + h.handshake).Milliseconds())
				state.SetupMS = &ms
			}
		}
		proxies = append(proxies, RoutedProxy{Proxy: *entry.p, EndpointRouting: state})
	}
	return proxies
}

type tierActivity struct {
	Available    int    `json:"available"`
	Reservations uint64 `json:"reservations"`
	Successes    uint64 `json:"dial_successes"`
	Failures     uint64 `json:"transport_failures"`
}

type RoutingStats struct {
	Scores           routingScoreStats             `json:"scores"`
	Tiers            map[routing.Tier]tierActivity `json:"tiers"`
	InUse            int                           `json:"in_use"`
	ConcurrencyLimit int                           `json:"per_endpoint_concurrency"`
	StartLimit       int                           `json:"starts_per_window"`
	WindowMS         int64                         `json:"window_ms"`
}

type businessRouting struct {
	scores   routingScoreStats
	history  map[string]*endpointHistory
	activity map[routing.Tier]tierActivity
}

func (b *businessRouting) endpoint(uri string) *endpointHistory {
	if b.history == nil {
		b.history = make(map[string]*endpointHistory)
	}
	if b.history[uri] == nil {
		b.history[uri] = &endpointHistory{}
	}
	return b.history[uri]
}

func (b *businessRouting) prune(now time.Time) {
	for uri, h := range b.history {
		if h.active == 0 && now.Sub(h.lastUsed) >= historyLifetime && now.Sub(h.updated) >= historyLifetime {
			delete(b.history, uri)
		}
	}
}

func (c *MemCache) RoutingStats() RoutingStats {
	c.proxies.l.Lock()
	defer c.proxies.l.Unlock()
	now := time.Now()
	stats := RoutingStats{
		Scores: c.business.scores, Tiers: make(map[routing.Tier]tierActivity),
		ConcurrencyLimit: maxEndpointConnections, StartLimit: maxStartsPerWindow, WindowMS: endpointWindow.Milliseconds(),
	}
	for _, tier := range []routing.Tier{routing.Preferred, routing.Regular, routing.Exploration, routing.Degraded} {
		stats.Tiers[tier] = c.business.activity[tier]
	}
	for _, entry := range c.proxies.pl {
		if entry.quarantining {
			continue
		}
		tier := c.business.history[entry.uri].tier(now)
		v := stats.Tiers[tier]
		v.Available++
		stats.Tiers[tier] = v
	}
	for _, h := range c.business.history {
		stats.InUse += h.active
	}
	return stats
}

func requestedTier(ticket int) routing.Tier {
	switch {
	case ticket < 70:
		return routing.Preferred
	case ticket < 90:
		return routing.Regular
	default:
		return routing.Exploration
	}
}

type rankedExit struct {
	entry *proxyEntry
	uri   string
	tier  routing.Tier
	score float64
}

// Roll once per selection, not once per endpoint: a large population of
// untested exits must not dilute the preferred tier's share.
func (c *MemCache) chooseExit(now time.Time, target string, excludedIPs map[string]struct{}, failed map[string]time.Time, tried map[string]struct{}, want routing.Tier) rankedExit {
	var best rankedExit
	for _, entry := range c.proxies.pl {
		if entry.quarantining {
			continue
		}
		if _, skip := excludedIPs[entry.p.IP]; skip {
			continue
		}
		uri := entry.uri
		if _, skip := tried[uri]; skip {
			continue
		}
		if _, skip := failed[uri]; skip {
			continue
		}
		h := c.business.history[uri]
		if h.full(now) {
			continue
		}
		tier := h.tier(now)
		// Disjoint score bands implement soft 70/20/10 allocation with
		// best-available fallback. Degraded exits are always last.
		score := h.rank(tier, target, now)
		switch {
		case tier == want:
			score += 40
		case tier == routing.Preferred:
			score += 30
		case tier == routing.Regular:
			score += 20
		case tier == routing.Exploration:
			score += 10
		}
		if want != "" {
			score += 0.25 * rand.Float64()
		}
		if best.entry == nil || score > best.score || (score == best.score && entry.getN() < best.entry.getN()) {
			best = rankedExit{entry, uri, tier, score}
		}
	}
	return best
}

// ReserveExit applies load limits atomically with selection. Callers must
// release even when the request is canceled before dialing begins.
func (c *MemCache) ReserveExit(req *http.Request, tried map[string]struct{}) (routing.Lease, error) {
	return c.pickExit(req, tried, requestedTier(rand.IntN(100)))
}

func (c *MemCache) reserve(chosen rankedExit, target string, now time.Time) routing.Lease {
	h := c.business.endpoint(chosen.uri)
	h.active++
	h.starts[h.nextStart] = now
	h.nextStart = (h.nextStart + 1) % len(h.starts)
	h.lastUsed = now
	if c.business.activity == nil {
		c.business.activity = make(map[routing.Tier]tierActivity)
	}
	v := c.business.activity[chosen.tier]
	v.Reservations++
	c.business.activity[chosen.tier] = v
	return routing.Lease{URI: chosen.uri, Tier: chosen.tier,
		Release: sync.OnceFunc(func() { c.proxies.l.Lock(); h.active--; c.proxies.l.Unlock() }),
		Report: func(result routing.Result) bool {
			return c.recordBusinessResult(chosen.uri, target, chosen.tier, result)
		},
	}
}
