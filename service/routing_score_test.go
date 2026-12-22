package service

import (
	"encoding/json"
	"errors"
	"math"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/naiba/proxyinabox"
	"github.com/naiba/proxyinabox/routing"
	"gorm.io/gorm"
)

func addScoredExit(t *testing.T, pool *MemCache, protocol, port string) proxyinabox.Proxy {
	t.Helper()
	p := proxyinabox.Proxy{IP: "192.0.2.61", Port: port, Protocol: protocol, LastVerify: time.Now().Add(-time.Minute)}
	if err := pool.UpsertProxy(p); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		pool.recordBusinessResult(p.URI(), "private.test:443", "", successfulDial(time.Now()))
	}
	for _, stored := range pool.GetAllProxies() {
		if stored.URI() == p.URI() {
			return stored
		}
	}
	t.Fatalf("missing %s", p.URI())
	return p
}

func checkpointScores(t *testing.T, pool *MemCache) {
	t.Helper()
	if err := pool.FlushRoutingScores(); err != nil {
		t.Fatal(err)
	}
}

func storedExit(t *testing.T, id uint) proxyinabox.Proxy {
	t.Helper()
	var p proxyinabox.Proxy
	if err := proxyinabox.DB.First(&p, id).Error; err != nil {
		t.Fatal(err)
	}
	return p
}

func TestRoutingScoreRestartPreservesOnlyBusinessEvidence(t *testing.T) {
	openVerificationDatabase(t)
	pool := newTestCache(t)
	checkpointScores(t, pool)
	if !pool.RoutingStats().Scores.LastSavedAt.IsZero() {
		t.Fatal("empty pool wrote a checkpoint")
	}
	p := addScoredExit(t, pool, "http", "8080")
	lease, err := pool.ReserveExit(routingRequest("private.test"), nil)
	if err != nil || lease.Tier != routing.Preferred {
		t.Fatal(lease, err)
	}
	defer lease.Done()
	pool.MarkProxyTargetFailure(p.URI(), "other.test:443")
	q := addScoredExit(t, pool, "socks5", "8080")
	pool.RecordEndpointResult(q.URI(), time.Now(), false)
	if storedExit(t, p.ID).RoutingScore != "" {
		t.Fatal("request feedback synchronously wrote a score")
	}
	checkpointScores(t, pool)
	first := pool.RoutingStats().Scores.LastSavedAt
	stored := storedExit(t, p.ID)
	if first.IsZero() || stored.RoutingScore == "" || strings.Contains(stored.RoutingScore, ".test") || !stored.UpdatedAt.Equal(p.UpdatedAt) || !stored.LastVerify.Equal(p.LastVerify) {
		t.Fatalf("unexpected score write: %+v", stored)
	}
	// A duplicate candidate and a successful recheck must not erase or promote
	// an endpoint that's still in the pool.
	if err := pool.UpsertProxy(p); err != nil {
		t.Fatal(err)
	}
	pool.MarkVerifySuccess(q, 45, time.Now(), false)
	reloaded := newTestCache(t)
	reloaded.load()
	stats := reloaded.RoutingStats()
	if stats.Scores.Restored != 2 || stats.Scores.Invalid != 0 || stats.InUse != 0 || stats.Tiers[routing.Preferred] != (tierActivity{Available: 1}) || stats.Tiers[routing.Degraded] != (tierActivity{Available: 1}) {
		t.Fatalf("wrong restart stats: %+v", stats)
	}
	for _, e := range reloaded.proxies.pl {
		h := reloaded.business.history[e.uri]
		if h == nil || h.score(time.Now()) != pool.business.history[e.uri].score(time.Now()) || h.targets != [8]targetSuccess{} || h.starts != [maxStartsPerWindow]time.Time{} || !e.lastDialFailure.IsZero() {
			t.Fatalf("unexpected restored evidence for %s: %+v", e.uri, h)
		}
	}
	payload, err := json.Marshal(reloaded.RoutedProxies())
	if err != nil || strings.Contains(string(payload), "RoutingScore") || strings.Contains(string(payload), "tcp_ns") || strings.Contains(string(payload), ".test") {
		t.Fatalf("public data leaked a checkpoint: %s %v", payload, err)
	}
	checkpointScores(t, reloaded)
	if !reloaded.RoutingStats().Scores.LastSavedAt.IsZero() {
		t.Fatal("unchanged evidence was rewritten")
	}
	chosen, err := reloaded.ReserveExit(routingRequest("private.test"), nil)
	if err != nil || chosen.URI != p.URI() || chosen.Tier != routing.Preferred {
		t.Fatal(chosen, err)
	}
	chosen.Done()
	if reloaded.RecordEndpointResult(q.URI(), time.Now(), false) {
		t.Fatal("restored a live circuit streak")
	}
}

func TestRoutingScoreDowntimeAndInvalidData(t *testing.T) {
	now := time.Date(2026, time.March, 1, 7, 8, 9, 0, time.UTC)
	const uri = "http://192.0.2.1:80"
	encode := func(s routingScore) string {
		data, err := json.Marshal(s)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	var h endpointHistory
	for range 3 {
		h.observe("private.test", successfulDial(now), now)
	}
	s := h.score(now)
	for _, tc := range []struct {
		age      time.Duration
		want     routing.Tier
		restored int
	}{
		{0, routing.Preferred, 1}, {evidenceHalfLife, routing.Regular, 1},
		{historyLifetime - time.Nanosecond, routing.Exploration, 1}, {historyLifetime, routing.Exploration, 0},
	} {
		var b businessRouting
		at := now.Add(tc.age)
		b.restoreScore(uri, encode(s), at)
		got := b.history[uri]
		if got.tier(at) != tc.want || b.scores.Restored != tc.restored || b.scores.Invalid != 0 {
			t.Fatalf("after %s: %v, %+v", tc.age, got.tier(at), b.scores)
		}
		if got != nil {
			continued := h
			continued.observe("", successfulDial(at), at)
			got.observe("", successfulDial(at), at)
			if got.score(at) != continued.score(at) {
				t.Fatalf("decay changed on restart after %s", tc.age)
			}
		}
	}
	h.observe("", routing.Result{}, now)
	var demoted businessRouting
	demoted.restoreScore(uri, encode(h.score(now)), now.Add(9*time.Minute))
	restored := demoted.history[uri]
	if restored.tier(now.Add(failureDemotion-time.Nanosecond)) != routing.Degraded || restored.tier(now.Add(failureDemotion)) == routing.Degraded {
		t.Fatal("restart changed the failure window")
	}
	invalid := []string{"{", "null", "{}", `{"version":1,"wins":1e500}`}
	for _, change := range []func(*routingScore){
		func(s *routingScore) { s.Version++ },
		func(s *routingScore) { s.LastSuccess = now.Add(time.Nanosecond) },
		func(s *routingScore) { s.LastSuccess = time.Time{} },
		func(s *routingScore) { s.Losses = -1 },
		func(s *routingScore) { s.Wins = 9 },
		func(s *routingScore) { s.TCP = -1 },
		func(s *routingScore) { s.Handshake = math.MaxInt64 },
		func(s *routingScore) { s.LastFailure = now.Add(-time.Minute); s.Losses = 1 },
	} {
		bad := s
		change(&bad)
		invalid = append(invalid, encode(bad))
	}
	for _, raw := range invalid {
		var b businessRouting
		b.restoreScore(uri, raw, now)
		if b.history[uri] != nil || b.scores.Invalid != 1 || b.scores.Restored != 0 {
			t.Errorf("invalid score accepted: %s", raw)
		}
	}
}

func TestRoutingScoreExpiryAndCorruptionAreLocal(t *testing.T) {
	db := openVerificationDatabase(t)
	pool := newTestCache(t)
	expired := addScoredExit(t, pool, "http", "80")
	invalid := addScoredExit(t, pool, "http", "81")
	valid := addScoredExit(t, pool, "http", "82")
	checkpointScores(t, pool)
	if err := db.Model(&invalid).UpdateColumn("routing_score", "{bad").Error; err != nil {
		t.Fatal(err)
	}
	// Exercise cleanup after GC has already removed the history object.
	delete(pool.business.history, expired.URI())
	checkpointScores(t, pool)
	if storedExit(t, expired.ID).RoutingScore != "" {
		t.Fatal("pruned score retained on disk")
	}
	reloaded := newTestCache(t)
	reloaded.load()
	if got := reloaded.RoutingStats(); got.Scores.Invalid != 1 || got.Scores.Restored != 1 || got.Tiers[routing.Exploration].Available != 2 || got.Tiers[routing.Preferred].Available != 1 {
		t.Fatal(got)
	}
	checkpointScores(t, reloaded)
	if storedExit(t, invalid.ID).RoutingScore != "" || storedExit(t, valid.ID).RoutingScore == "" {
		t.Fatal("invalid checkpoint cleanup affected a different endpoint")
	}
}

func TestRoutingScoreLoadRequiresEligibleAndFreshEndpoint(t *testing.T) {
	db := openVerificationDatabase(t)
	pool := newTestCache(t)
	p := addScoredExit(t, pool, "http", "80")
	checkpointScores(t, pool)
	// Simulate a database in which an older writer only changed availability.
	if err := db.Model(&p).UpdateColumn("available", false).Error; err != nil {
		t.Fatal(err)
	}
	pool = newTestCache(t)
	pool.load()
	if pool.ProxyLength() != 0 || pool.RoutingStats().Scores.Restored != 0 {
		t.Fatal("quarantined endpoint restored")
	}
	pool.MarkVerifySuccess(p, 100, time.Now(), true)
	if !pool.HasProxy(p.URI()) || storedExit(t, p.ID).RoutingScore != "" {
		t.Fatal("recovery retained a stale score")
	}
	addScoredExit(t, pool, "http", "80")
	checkpointScores(t, pool)
	if err := db.Create(&proxyinabox.BlockedIP{IP: p.IP, LockedUntil: time.Now().Add(time.Hour)}).Error; err != nil {
		t.Fatal(err)
	}
	locked := newTestCache(t)
	locked.load()
	if locked.ProxyLength() != 0 || locked.RoutingStats().Scores.Restored != 0 {
		t.Fatal("locked endpoint restored")
	}
	if err := db.Where("ip = ?", p.IP).Delete(&proxyinabox.BlockedIP{}).Error; err != nil {
		t.Fatal(err)
	}
	stale := pool.business.history[p.URI()].score(time.Now())
	stale.LastSuccess = time.Now().Add(-historyLifetime)
	raw, err := json.Marshal(stale)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&p).UpdateColumn("routing_score", string(raw)).Error; err != nil {
		t.Fatal(err)
	}
	cold := newTestCache(t)
	cold.load()
	if got := cold.RoutingStats(); got.Scores.Restored != 0 || got.Scores.Invalid != 0 || got.Tiers[routing.Exploration].Available != 1 {
		t.Fatal(got)
	}
	checkpointScores(t, cold)
	if storedExit(t, p.ID).RoutingScore != "" {
		t.Fatal("expired checkpoint not cleared")
	}
}

func TestRoutingScoreWithdrawalIsAtomic(t *testing.T) {
	for _, cause := range []string{"verification", "quarantine", "ip lock", "stale cleanup"} {
		t.Run(cause, func(t *testing.T) {
			openVerificationDatabase(t)
			pool := newTestCache(t)
			p := addScoredExit(t, pool, "http", "80")
			other := addScoredExit(t, pool, "http", "81")
			checkpointScores(t, pool)
			p = storedExit(t, p.ID)
			if p.RoutingScore == "" {
				t.Fatal("missing initial score")
			}
			switch cause {
			case "verification":
				if pool.MarkVerifyFailed(p) != 1 {
					t.Fatal("failure not recorded")
				}
			case "quarantine":
				pool.MarkProxyUnavailable(p.URI())
			case "ip lock":
				for i := 1; i <= proxyFailureLockThreshold; i++ {
					if pool.RecordFailure(p.IP) != (i == proxyFailureLockThreshold) {
						t.Fatal("incorrect lock threshold")
					}
				}
				if storedExit(t, p.ID).RoutingScore != "" || storedExit(t, other.ID).RoutingScore != "" {
					t.Fatal("IP lock retained a score")
				}
			case "stale cleanup":
				pool.CleanupStaleProxies(time.Second)
			}
			// No scheduled checkpoint between withdrawal and restart.
			cold := newTestCache(t)
			cold.load()
			if cold.HasProxy(p.URI()) {
				t.Fatal("removed endpoint loaded")
			}
			if cause == "verification" || cause == "quarantine" {
				if storedExit(t, p.ID).RoutingScore != "" || !cold.HasProxy(other.URI()) || cold.business.history[other.URI()].tier(time.Now()) != routing.Preferred {
					t.Fatal("withdrawal affected the wrong port")
				}
				if cause == "verification" {
					cold.MarkVerifySuccess(p, 100, time.Now(), false)
				} else if err := cold.UpsertProxy(p); err != nil {
					t.Fatal(err)
				}
				cold = newTestCache(t)
				cold.load()
				if !cold.HasProxy(p.URI()) || cold.business.history[p.URI()] != nil {
					t.Fatal("re-admission revived a withdrawn score")
				}
			} else if cold.ProxyLength() != 0 || cold.RoutingStats().Scores.Restored != 0 {
				t.Fatal("locked or deleted endpoint restored")
			}
		})
	}
}

func TestRoutingScoreBatchRollbackAndRetry(t *testing.T) {
	db := openVerificationDatabase(t)
	pool := newTestCache(t)
	p := addScoredExit(t, pool, "http", "8080")
	q := addScoredExit(t, pool, "http", "8081")
	injected := errors.New("checkpoint write failed")
	writes := 0
	if err := db.Callback().Update().Before("gorm:update").Register("fail_second_score_write", func(tx *gorm.DB) {
		writes++
		if writes == 2 {
			tx.AddError(injected)
		}
	}); err != nil {
		t.Fatal(err)
	}
	if err := pool.FlushRoutingScores(); !errors.Is(err, injected) {
		t.Fatalf("unexpected error: %v", err)
	}
	if storedExit(t, p.ID).RoutingScore != "" || storedExit(t, q.ID).RoutingScore != "" {
		t.Fatal("failed write committed a partial snapshot")
	}
	if got := pool.RoutingStats(); got.Scores.SaveErrors != 1 || !got.Scores.LastSavedAt.IsZero() || got.Tiers[routing.Preferred].Available != 2 {
		t.Fatal(got)
	}
	checkpointScores(t, pool)
	checkpointScores(t, pool)
	if writes != 4 || storedExit(t, p.ID).RoutingScore == "" || storedExit(t, q.ID).RoutingScore == "" || pool.RoutingStats().Scores.LastSavedAt.IsZero() {
		t.Fatalf("failed to retry or rewrote unchanged scores: %d writes", writes)
	}
}

func TestRoutingScoreFlushDoesNotBlockSchedulingOrLoseFeedback(t *testing.T) {
	db := openVerificationDatabase(t)
	pool := newTestCache(t)
	p := addScoredExit(t, pool, "http", "8080")
	entered, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	pause := sync.OnceFunc(func() { close(entered); <-release })
	if err := db.Callback().Update().Before("gorm:update").Register("pause_score_write", func(*gorm.DB) { pause() }); err != nil {
		t.Fatal(err)
	}
	var workers sync.WaitGroup
	defer workers.Wait()
	defer unblock()
	workers.Go(func() {
		if err := pool.FlushRoutingScores(); err != nil {
			t.Error(err)
		}
	})
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("checkpoint did not start")
	}
	feedback := make(chan struct{})
	workers.Go(func() {
		defer close(feedback)
		lease, err := pool.ReserveExit(routingRequest("during-write.test"), nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer lease.Done()
		lease.Report(routing.Result{Started: time.Now()})
	})
	select {
	case <-feedback:
	case <-time.After(time.Second):
		t.Fatal("score persistence blocked live scheduling")
	}
	workers.Go(func() {
		if err := pool.FlushRoutingScores(); err != nil {
			t.Error(err)
		}
	})
	unblock()
	workers.Wait()
	reloaded := newTestCache(t)
	reloaded.load()
	if got := reloaded.business.history[p.URI()]; got == nil || got.tier(time.Now()) != routing.Degraded || got.losses != 1 || got.active != 0 {
		t.Fatalf("lost concurrent feedback: %+v", got)
	}
}
