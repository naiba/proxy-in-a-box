package mitm

import (
	"math"
	"sync"
	"time"

	"github.com/naiba/proxyinabox/routing"
)

// One observation per completed HTTP exchange or CONNECT setup. A tunnel's
// lifetime and the encrypted target response are deliberately not measured.
type requestObservation struct {
	started                                   time.Time
	attempts                                  int
	success, tunnel, exhausted, budgetExpired bool
	endpointTrips                             int
	failures                                  []string
	status                                    int
	winningAttempt, hedges                    int
	hedgeWon                                  bool
	stage, cancelStage                        string
	cancelAfter                               time.Duration
}

type RequestOutcomes struct {
	Completed          uint64                                    `json:"completed"`
	Succeeded          uint64                                    `json:"succeeded"`
	SuccessRate        float64                                   `json:"success_rate"`
	Tunnels            uint64                                    `json:"tunnels_established"`
	HTTPResponses      uint64                                    `json:"http_responses"`
	HTTP4xx            uint64                                    `json:"http_4xx"`
	HTTP5xx            uint64                                    `json:"http_5xx"`
	SuccessByAttempt   [maxConfiguredUpstreamAttempts]uint64     `json:"success_by_attempt"`
	Failures           map[string]uint64                         `json:"failure_reasons"`
	Hedges             uint64                                    `json:"hedged_dials"`
	HedgeWins          uint64                                    `json:"hedge_wins"`
	CanceledByStage    map[string]uint64                         `json:"canceled_by_stage"`
	CanceledByAttempts [maxConfiguredUpstreamAttempts + 1]uint64 `json:"canceled_by_attempts_started"`
	CanceledAfter      [5]uint64                                 `json:"canceled_after_buckets"`
	Exhausted          uint64                                    `json:"retries_exhausted"`
	BudgetExpired      uint64                                    `json:"budget_expired"`
	EndpointTrips      uint64                                    `json:"endpoint_circuits_opened"`
	P50                int64                                     `json:"p50_ms"`
	P95                int64                                     `json:"p95_ms"`
	P99                int64                                     `json:"p99_ms"`
}

type outcomeBucket struct {
	minute int64
	counts RequestOutcomes
	// Upper bounds 1.05^i ms cover the entire time.Duration range.
	latency [640]uint64
}

type requestMetrics struct {
	mu     sync.Mutex
	all    outcomeBucket
	recent [60]outcomeBucket
}

type RequestDiagnostics struct {
	All             RequestOutcomes        `json:"all"`
	Recent          RequestOutcomes        `json:"recent_60m"`
	MaxAttempts     int                    `json:"max_attempts"`
	ConnectTimeout  int64                  `json:"connect_timeout_ms"`
	TotalTimeout    int64                  `json:"total_timeout_ms"`
	HedgeDelay      int64                  `json:"hedge_delay_ms"`
	AdaptiveHedgeMS map[routing.Tier]int64 `json:"adaptive_hedge_ms,omitempty"`
}

func (m *requestMetrics) record(o requestObservation, now time.Time) {
	minute := now.Unix() / 60
	elapsed := max(1.0, float64(now.Sub(o.started))/float64(time.Millisecond))
	index := int(math.Ceil(math.Log(elapsed) / math.Log(1.05)))
	m.mu.Lock()
	defer m.mu.Unlock()
	bucket := &m.recent[minute%60]
	if bucket.minute != minute {
		*bucket = outcomeBucket{minute: minute}
	}
	for _, b := range []*outcomeBucket{&m.all, bucket} {
		b.latency[index]++
		c := &b.counts
		c.Completed++
		c.Hedges += uint64(o.hedges)
		if o.cancelStage != "" {
			if c.CanceledByStage == nil {
				c.CanceledByStage = make(map[string]uint64)
			}
			c.CanceledByStage[o.cancelStage]++
			c.CanceledByAttempts[o.attempts]++
			bucket := 0
			for _, limit := range []time.Duration{time.Second, 3 * time.Second, 5 * time.Second, 10 * time.Second} {
				if o.cancelAfter > limit {
					bucket++
				}
			}
			c.CanceledAfter[bucket]++
		}
		if o.success {
			c.Succeeded++
			if o.hedgeWon {
				c.HedgeWins++
			}
			winner := o.winningAttempt
			if winner == 0 {
				winner = o.attempts
			}
			if winner > 0 {
				c.SuccessByAttempt[winner-1]++
			}
			if o.tunnel {
				c.Tunnels++
			} else {
				c.HTTPResponses++
				switch o.status / 100 {
				case 4:
					c.HTTP4xx++
				case 5:
					c.HTTP5xx++
				}
			}
		}
		if o.exhausted {
			c.Exhausted++
		}
		if o.budgetExpired {
			c.BudgetExpired++
		}
		c.EndpointTrips += uint64(o.endpointTrips)
		if c.Failures == nil {
			c.Failures = make(map[string]uint64)
		}
		for _, reason := range o.failures {
			c.Failures[reason]++
		}
	}
}

func (b *outcomeBucket) merge(src *outcomeBucket) {
	c, other := &b.counts, &src.counts
	c.Completed += other.Completed
	c.Hedges += other.Hedges
	c.HedgeWins += other.HedgeWins
	if c.CanceledByStage == nil {
		c.CanceledByStage = make(map[string]uint64)
	}
	for key, n := range other.CanceledByStage {
		c.CanceledByStage[key] += n
	}
	for i, n := range other.CanceledByAttempts {
		c.CanceledByAttempts[i] += n
	}
	for i, n := range other.CanceledAfter {
		c.CanceledAfter[i] += n
	}
	c.Succeeded += other.Succeeded
	c.Tunnels += other.Tunnels
	c.HTTPResponses += other.HTTPResponses
	c.HTTP4xx += other.HTTP4xx
	c.HTTP5xx += other.HTTP5xx
	c.Exhausted += other.Exhausted
	c.BudgetExpired += other.BudgetExpired
	c.EndpointTrips += other.EndpointTrips
	for i, n := range other.SuccessByAttempt {
		c.SuccessByAttempt[i] += n
	}
	if c.Failures == nil {
		c.Failures = make(map[string]uint64)
	}
	for key, n := range other.Failures {
		c.Failures[key] += n
	}
	for i, n := range src.latency {
		b.latency[i] += n
	}
}

func (b *outcomeBucket) snapshot() RequestOutcomes {
	c := b.counts
	if c.Completed == 0 {
		c.Failures = map[string]uint64{}
		c.CanceledByStage = map[string]uint64{}
		return c
	}
	c.SuccessRate = float64(c.Succeeded) / float64(c.Completed)
	percentile := func(percent uint64) int64 {
		rank := (c.Completed*percent + 99) / 100
		for i, n := range b.latency {
			if rank <= n {
				return int64(math.Ceil(math.Pow(1.05, float64(i))))
			}
			rank -= n
		}
		return 0
	}
	c.P50, c.P95, c.P99 = percentile(50), percentile(95), percentile(99)
	return c
}

// RequestDiagnostics returns detached snapshots; no target, address or raw
// error is ever used as a metric label.
func (m *MITM) RequestDiagnostics(now time.Time) RequestDiagnostics {
	var all, recent outcomeBucket
	minute := now.Unix() / 60
	metrics := &m.metrics
	metrics.mu.Lock()
	all.merge(&metrics.all)
	for i := range metrics.recent {
		b := &metrics.recent[i]
		if b.counts.Completed > 0 && b.minute > minute-60 && b.minute <= minute {
			recent.merge(b)
		}
	}
	metrics.mu.Unlock()
	diagnostics := RequestDiagnostics{
		All: all.snapshot(), Recent: recent.snapshot(), MaxAttempts: m.upstreamAttemptLimit(),
		ConnectTimeout: m.upstreamConnectTimeout().Milliseconds(), TotalTimeout: m.upstreamTotalTimeout().Milliseconds(),
		HedgeDelay: m.hedgeDelay().Milliseconds(),
	}
	if m.ReserveExit != nil && m.UpstreamHedgeDelay == 0 {
		diagnostics.HedgeDelay = 0
		diagnostics.AdaptiveHedgeMS = make(map[routing.Tier]int64)
		for _, tier := range []routing.Tier{routing.Preferred, routing.Regular, routing.Exploration, routing.Degraded} {
			diagnostics.AdaptiveHedgeMS[tier] = m.hedgeDelayFor(tier).Milliseconds()
		}
	}
	return diagnostics
}
