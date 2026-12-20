package crawler

import (
	"math/rand/v2"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/naiba/proxyinabox"
)

const defaultMaxCandidatesPerFetch = 200

type SourceCandidateStats struct {
	Checks        uint64  `json:"candidate_checks"`
	Success       uint64  `json:"candidate_success"`
	Failure       uint64  `json:"candidate_failure"`
	Yield         float64 `json:"candidate_yield"`
	RecentChecks  uint64  `json:"candidate_recent_checks"`
	RecentSuccess uint64  `json:"candidate_recent_success"`
	RecentYield   float64 `json:"candidate_recent_yield"`
	CurrentLimit  int     `json:"candidate_limit"`
	Pending       int     `json:"candidate_pending"`
	Superseded    uint64  `json:"candidate_superseded"`
	Admitted      uint64  `json:"candidate_admitted"`
	Capped        uint64  `json:"candidate_capped"`
	Filtered      uint64  `json:"candidate_filtered"`
	Duplicate     uint64  `json:"candidate_duplicate"`
}

type sourceCandidateCounter struct {
	checks         uint64
	success        uint64
	failure        uint64
	pending        int
	superseded     uint64
	admitted       uint64
	capped         uint64
	filtered       uint64
	duplicate      uint64
	recentOutcomes [256]bool
	recentCount    int
	recentSuccess  int
	recentIndex    int
}

var sourceCandidateCounters = struct {
	sync.RWMutex
	bySource map[string]*sourceCandidateCounter
}{bySource: make(map[string]*sourceCandidateCounter)}

var queuedCandidates sync.Map
var queuedCandidateCount atomic.Int64

func configuredMaxCandidatesPerFetch() int {
	limit := proxyinabox.Config.SourceFetch.MaxCandidatesPerFetch
	if limit <= 0 {
		return defaultMaxCandidatesPerFetch
	}
	if limit > 10_000 {
		return 10_000
	}
	return limit
}

func sourceCandidateSnapshot(source string) SourceCandidateStats {
	sourceCandidateCounters.RLock()
	counter := sourceCandidateCounters.bySource[source]
	var copy sourceCandidateCounter
	if counter != nil {
		copy = *counter
	}
	sourceCandidateCounters.RUnlock()
	yield := 0.0
	if copy.checks > 0 {
		yield = float64(copy.success) / float64(copy.checks)
	}
	recentYield := 0.0
	if copy.recentCount > 0 {
		recentYield = float64(copy.recentSuccess) / float64(copy.recentCount)
	}
	return SourceCandidateStats{
		Checks: copy.checks, Success: copy.success, Failure: copy.failure,
		Yield: yield, RecentChecks: uint64(copy.recentCount),
		RecentSuccess: uint64(copy.recentSuccess), RecentYield: recentYield,
		CurrentLimit: configuredMaxCandidatesPerFetch(),
		Pending:      copy.pending, Superseded: copy.superseded,
		Admitted: copy.admitted, Capped: copy.capped,
		Filtered: copy.filtered, Duplicate: copy.duplicate,
	}
}

func updateSourceCandidateCounter(source string, update func(*sourceCandidateCounter)) {
	if source == "" {
		source = "unknown"
	}
	sourceCandidateCounters.Lock()
	counter := sourceCandidateCounters.bySource[source]
	if counter == nil {
		counter = &sourceCandidateCounter{}
		sourceCandidateCounters.bySource[source] = counter
	}
	update(counter)
	sourceCandidateCounters.Unlock()
}

func recordSourceCandidateAttempt(source string) {
	updateSourceCandidateCounter(source, func(counter *sourceCandidateCounter) { counter.checks++ })
}

func recordSourceCandidateResult(source string, success bool) {
	updateSourceCandidateCounter(source, func(counter *sourceCandidateCounter) {
		if success {
			counter.success++
		} else {
			counter.failure++
		}
		if counter.recentCount == len(counter.recentOutcomes) {
			if counter.recentOutcomes[counter.recentIndex] {
				counter.recentSuccess--
			}
		} else {
			counter.recentCount++
		}
		counter.recentOutcomes[counter.recentIndex] = success
		if success {
			counter.recentSuccess++
		}
		counter.recentIndex = (counter.recentIndex + 1) % len(counter.recentOutcomes)
	})
}

func releaseQueuedCandidate(uri string) {
	if _, loaded := queuedCandidates.LoadAndDelete(uri); loaded {
		queuedCandidateCount.Add(-1)
	}
}

// Retain only a bounded sample, not the backing array of a whole source download.
func admitCandidates(source string, proxies []proxyinabox.Proxy) []proxyinabox.Proxy {
	limit := configuredMaxCandidatesPerFetch()
	rand.Shuffle(len(proxies), func(i, j int) { proxies[i], proxies[j] = proxies[j], proxies[i] })
	batch := make([]proxyinabox.Proxy, 0, min(limit, len(proxies)))
	var filtered, duplicate, capped uint64
	for i, p := range proxies {
		if len(batch) == limit {
			capped = uint64(len(proxies) - i)
			break
		}
		p.Source = source
		p.IP = strings.TrimSpace(p.IP)
		proxyURI := p.URI()
		if proxyinabox.CI.IsIPLocked(p.IP) {
			filtered++
			continue
		}
		if proxyinabox.CI.HasProxy(proxyURI) {
			candidateFailures.clear(proxyURI)
			filtered++
			continue
		}
		if !proxyinabox.CI.IsProxyValidationDue(proxyURI) || !candidateFailures.isDue(proxyURI, time.Now()) {
			filtered++
			continue
		}
		if _, loaded := queuedCandidates.LoadOrStore(proxyURI, struct{}{}); loaded {
			duplicate++
			continue
		}
		queuedCandidateCount.Add(1)
		batch = append(batch, p)
	}
	runtimeMetrics.skipDuplicate.Add(duplicate)
	updateSourceCandidateCounter(source, func(c *sourceCandidateCounter) {
		c.superseded += uint64(c.pending)
		c.pending = len(batch)
		c.admitted += uint64(len(batch))
		c.filtered += filtered
		c.duplicate += duplicate
		c.capped += capped
	})
	return batch
}
