package service

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/naiba/proxyinabox"
	"github.com/naiba/proxyinabox/routing"
)

func routingPool(t *testing.T, count int) *MemCache {
	t.Helper()
	c := newTestCache(t)
	for i := range count {
		p := &proxyinabox.Proxy{IP: fmt.Sprintf("192.0.2.%d", i+1), Port: "8080", Protocol: "http", Source: "same-feed"}
		c.proxies.pl = append(c.proxies.pl, &proxyEntry{p: p, uri: p.URI()})
		c.proxies.index[p.URI()] = struct{}{}
	}
	return c
}

func routingRequest(host string) *http.Request {
	return httptest.NewRequest(http.MethodConnect, host+":443", nil)
}

func successfulDial(now time.Time) routing.Result {
	return routing.Result{Started: now, Success: true, TCP: 100 * time.Millisecond, Handshake: 200 * time.Millisecond}
}

func TestEndpointEvidenceDecayAndLatency(t *testing.T) {
	now := time.Now()
	fast := successfulDial(now)
	var h endpointHistory
	if h.tier(now) != routing.Exploration {
		t.Fatal("untested exit not exploratory")
	}
	for i, want := range []routing.Tier{routing.Regular, routing.Regular, routing.Preferred} {
		h.observe("target", fast, now)
		if got := h.tier(now); got != want {
			t.Fatalf("after %d wins: %s want %s", i+1, got, want)
		}
	}
	if h.tier(now.Add(evidenceHalfLife)) != routing.Regular || h.tier(now.Add(historyLifetime)) != routing.Exploration {
		t.Fatal("stale successes did not decay")
	}
	h.observe("target", routing.Result{Started: now}, now)
	if h.tier(now) != routing.Degraded || h.tier(now.Add(failureDemotion)) == routing.Degraded {
		t.Fatal("incorrect failure demotion window")
	}
	h.observe("target", fast, now)
	if h.tier(now) != routing.Regular {
		t.Fatalf("low reliability elevated: %+v", h)
	}
	for range 5 {
		h.observe("target", fast, now)
	}
	if h.tier(now) != routing.Preferred {
		t.Fatal("business recovery did not promote")
	}
	for _, tc := range []struct {
		tcp, handshake time.Duration
		want           routing.Tier
	}{
		{0, 0, routing.Regular}, {time.Second, 200 * time.Millisecond, routing.Preferred},
		{time.Second, 200*time.Millisecond + time.Microsecond, routing.Regular}, {1300 * time.Millisecond, 0, routing.Regular},
	} {
		var slow endpointHistory
		for range 3 {
			slow.observe("target", routing.Result{Success: true, TCP: tc.tcp, Handshake: tc.handshake}, now)
		}
		if got := slow.tier(now); got != tc.want {
			t.Errorf("TCP=%s handshake=%s tier=%s want %s", tc.tcp, tc.handshake, got, tc.want)
		}
	}
}

func TestRoutingWeightsExclusionsAndFallback(t *testing.T) {
	c := routingPool(t, 4)
	now := time.Now()
	proxies := c.GetAllProxies()
	for i, n := range []int{3, 1, 0, 0} {
		for range n {
			c.business.endpoint(proxies[i].URI()).observe("other", successfulDial(now), now)
		}
	}
	c.business.endpoint(proxies[3].URI()).observe("other", routing.Result{}, now)
	counts := map[routing.Tier]int{}
	for ticket := range 100 {
		choice := c.chooseExit(now, "target", nil, nil, nil, requestedTier(ticket))
		counts[choice.tier]++
	}
	if counts[routing.Preferred] != 70 || counts[routing.Regular] != 20 || counts[routing.Exploration] != 10 || counts[routing.Degraded] != 0 {
		t.Fatal(counts)
	}
	tried := map[string]struct{}{proxies[0].URI(): {}}
	failed := map[string]time.Time{proxies[1].URI(): now.Add(time.Hour)}
	ips := map[string]struct{}{proxies[2].IP: {}}
	if got := c.chooseExit(now, "target", nil, nil, tried, routing.Preferred); got.uri != proxies[1].URI() {
		t.Fatalf("did not fall back to regular: %+v", got)
	}
	if got := c.chooseExit(now, "target", nil, failed, tried, routing.Preferred); got.uri != proxies[2].URI() {
		t.Fatalf("did not explore: %+v", got)
	}
	if got := c.chooseExit(now, "target", ips, failed, tried, routing.Regular); got.uri != proxies[3].URI() {
		t.Fatalf("degraded fallback: %+v", got)
	}
	c.proxies.pl[3].quarantining = true
	if got := c.chooseExit(now, "target", ips, failed, tried, routing.Exploration); got.entry != nil {
		t.Fatalf("quarantining endpoint selected: %+v", got)
	}
}

func TestTargetAffinityAndConnectionLoad(t *testing.T) {
	c := routingPool(t, 2)
	now := time.Now()
	proxies := c.GetAllProxies()
	fast, known := c.business.endpoint(proxies[0].URI()), c.business.endpoint(proxies[1].URI())
	slower := successfulDial(now)
	slower.Handshake = 900 * time.Millisecond
	for range 3 {
		fast.observe("other", successfulDial(now), now)
		known.observe("target", slower, now)
	}
	selectFor := func(target string) string { return c.chooseExit(now, target, nil, nil, nil, routing.Preferred).uri }
	if selectFor("new") != proxies[0].URI() || selectFor("target") != proxies[1].URI() {
		t.Fatal("missing target preference or latency ranking")
	}
	known.active = 1
	if selectFor("target") != proxies[0].URI() {
		t.Fatal("busy endpoint preferred over faster idle route")
	}
	known.active = 0
	for i := range len(known.targets) {
		known.observe(fmt.Sprint(i), slower, now)
	}
	if selectFor("target") != proxies[0].URI() {
		t.Fatal("old target affinity not evicted")
	}
	known.observe("target", slower, now)
	if known.rank(routing.Regular, "target", now.Add(evidenceHalfLife)) != known.rank(routing.Regular, "unknown", now.Add(evidenceHalfLife)) {
		t.Fatal("expired target affinity")
	}
}

func TestTargetRejectionExpiresWithoutRevivingAffinity(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := routingPool(t, 2)
		p := c.GetAllProxies()
		req := routingRequest("target.test")
		now := time.Now()
		for i := range p {
			h := c.business.endpoint(p[i].URI())
			result := successfulDial(now)
			if i == 1 {
				result.Handshake = 900 * time.Millisecond
			}
			for range 4 {
				h.observe("other.test:443", result, now)
			}
			if i == 1 {
				h.observe(req.Host, result, now)
			}
		}
		chosen, err := c.pickExit(req, nil, routing.Preferred)
		if err != nil || chosen.URI != p[1].URI() {
			t.Fatalf("initial affinity: %v %s", err, chosen.URI)
		}
		chosen.Done()
		c.MarkProxyTargetFailure(p[1].URI(), req.Host)
		time.Sleep(endpointWindow)
		if lease, err := c.ReserveExit(req, map[string]struct{}{p[0].URI(): {}}); err == nil {
			lease.Done()
			t.Fatal("used an open target circuit")
		}
		h := c.business.history[p[1].URI()]
		if h.tier(time.Now()) != routing.Preferred || h.rank(routing.Preferred, "other.test:443", time.Now()) <= h.rank(routing.Preferred, req.Host, time.Now()) {
			t.Fatal("rejection changed global health or unrelated target history")
		}
		time.Sleep(c.domains.failureTTL - endpointWindow)
		next, err := c.pickExit(req, nil, routing.Preferred)
		if err != nil || next.URI != p[0].URI() {
			t.Fatalf("rejected route still preferred: %s %v", next.URI, err)
		}
		next.Done()
		retry, err := c.ReserveExit(req, nil)
		if err != nil || retry.URI != p[1].URI() {
			t.Fatalf("expired circuit still blocked: %s %v", retry.URI, err)
		}
		retry.Done()
	})
}

func TestLeaseLimitsAndExactWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := routingPool(t, 1)
		var leases []routing.Lease
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if _, err := c.ReserveExit(routingRequest("canceled").WithContext(ctx), nil); err != context.Canceled {
			t.Fatal(err)
		}
		for i := range maxEndpointConnections {
			lease, err := c.ReserveExit(routingRequest(fmt.Sprintf("host%d.test", i)), nil)
			if err != nil {
				t.Fatal(err)
			}
			leases = append(leases, lease)
		}
		if _, err := c.ReserveExit(routingRequest("full"), nil); err == nil {
			t.Fatal("exceeded concurrency limit")
		}
		for _, lease := range leases {
			lease.Done()
			lease.Done()
		}
		if c.RoutingStats().InUse != 0 {
			t.Fatal("non-idempotent release")
		}
		if _, err := c.ReserveExit(routingRequest("host0.test"), nil); err == nil {
			t.Fatal("same IP reused for target too soon")
		}
		last, err := c.ReserveExit(routingRequest("fourth"), nil)
		if err != nil {
			t.Fatal(err)
		}
		last.Done()
		time.Sleep(endpointWindow - time.Nanosecond)
		if _, err := c.ReserveExit(routingRequest("fifth"), nil); err == nil {
			t.Fatal("rate limit not enforced")
		}
		time.Sleep(time.Nanosecond)
		next, err := c.ReserveExit(routingRequest("host0.test"), nil)
		if err != nil {
			t.Fatal(err)
		}
		c.business.prune(time.Now().Add(historyLifetime))
		if len(c.business.history) != 1 {
			t.Fatal("pruned active lease")
		}
		next.Done()
		c.business.prune(time.Now().Add(historyLifetime))
		if len(c.business.history) != 0 {
			t.Fatal("inactive evidence retained")
		}
		if stats := c.RoutingStats(); stats.InUse != 0 || stats.Tiers[routing.Exploration].Reservations != 5 {
			t.Fatalf("stats=%+v", stats)
		}
	})
}

func TestConcurrentReservationsAreAtomic(t *testing.T) {
	c := routingPool(t, 2)
	results := make(chan routing.Lease, 64)
	var group sync.WaitGroup
	for i := range cap(results) {
		group.Go(func() {
			l, err := c.ReserveExit(routingRequest(fmt.Sprintf("host%d.test", i)), nil)
			if err == nil {
				results <- l
			}
			c.RoutingStats()
		})
	}
	group.Wait()
	close(results)
	if stats := c.RoutingStats(); stats.InUse != 6 || len(results) != 6 {
		t.Fatalf("unexpected load: %+v leases=%d", stats, len(results))
	}
	for lease := range results {
		group.Go(func() { lease.Report(successfulDial(time.Now())); lease.Done() })
		group.Go(lease.Done)
	}
	group.Wait()
	stats := c.RoutingStats()
	if stats.InUse != 0 || stats.Tiers[routing.Preferred].Available != 2 || stats.Tiers[routing.Exploration].Successes != 6 {
		t.Fatal(stats)
	}
}

func TestRoutingSnapshotSeparatesProbeAndDialTime(t *testing.T) {
	c := routingPool(t, 1)
	c.proxies.pl[0].p.Delay = 900
	if got := c.RoutedProxies()[0]; got.SetupMS != nil || got.Active != 0 || got.Tier != routing.Exploration {
		t.Fatal(got.EndpointRouting)
	}
	lease, err := c.ReserveExit(routingRequest("target.test"), nil)
	if err != nil {
		t.Fatal(err)
	}
	lease.Report(successfulDial(time.Now()))
	got := c.RoutedProxies()[0]
	if got.Active != 1 || got.Delay != 900 || got.SetupMS == nil || *got.SetupMS != 300 || got.Tier != routing.Regular {
		t.Fatal(got.EndpointRouting)
	}
	*got.SetupMS = 0
	lease.Done()
	if snapshot := c.RoutedProxies()[0]; snapshot.Active != 0 || *snapshot.SetupMS != 300 {
		t.Fatal(snapshot.EndpointRouting)
	}
}

func TestVerificationDuringBusinessDialOnlyResetsCircuit(t *testing.T) {
	setupTestDB(t)
	c := newTestCache(t)
	if err := c.UpsertProxy(proxyinabox.Proxy{IP: "192.0.2.17", Port: "8080", Protocol: "http", LastVerify: time.Now()}); err != nil {
		t.Fatal(err)
	}
	p := c.GetAllProxies()[0]
	lease, err := c.ReserveExit(routingRequest("slow.test"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Done()
	started := time.Now()
	c.MarkVerifySuccess(p, 1, time.Now(), true)
	if lease.Report(routing.Result{Started: started}) || c.RoutingStats().Tiers[routing.Degraded].Available != 1 {
		t.Fatal("concurrent verification suppressed business feedback or opened a circuit")
	}
	if c.RecordEndpointResult(p.URI(), time.Now(), false) || !c.HasProxy(p.URI()) {
		t.Fatal("pre-verification failure counted toward circuit")
	}
	if !c.RecordEndpointResult(p.URI(), time.Now(), false) || c.HasProxy(p.URI()) {
		t.Fatal("two new failures did not open the circuit")
	}
}

func TestRoutineRecoveryCannotPromoteOrResetLoad(t *testing.T) {
	setupTestDB(t)
	c := newTestCache(t)
	p := proxyinabox.Proxy{IP: "192.0.2.3", Port: "8080", Protocol: "http", LastVerify: time.Now()}
	if err := c.UpsertProxy(p); err != nil {
		t.Fatal(err)
	}
	p = c.GetAllProxies()[0]
	now := time.Now()
	for range 4 {
		c.business.endpoint(p.URI()).observe("target", successfulDial(now), now)
	}
	stale, err := c.ReserveExit(routingRequest("stale"), nil)
	if err != nil || stale.Tier != routing.Preferred {
		t.Fatal(stale.Tier, err)
	}
	if c.RecordEndpointResult(p.URI(), time.Now(), false) {
		t.Fatal("first failure quarantined")
	}
	c.MarkVerifySuccess(p, 1, time.Now(), true)
	if c.RoutingStats().Tiers[routing.Degraded].Available != 1 {
		t.Fatal("verification erased business failure")
	}
	if c.MarkVerifyFailed(p) != 1 {
		t.Fatal("verification did not remove endpoint")
	}
	c.MarkVerifySuccess(p, 1, time.Now(), true)
	stale.Report(successfulDial(now))
	if stats := c.RoutingStats(); stats.InUse != 1 || stats.Tiers[routing.Degraded].Available != 1 {
		t.Fatalf("late success after recovery: %+v", stats)
	}
	stale.Done()
	fresh, err := c.ReserveExit(routingRequest("fresh"), nil)
	if err != nil {
		t.Fatal(err)
	}
	fresh.Report(successfulDial(time.Now()))
	fresh.Done()
	if stats := c.RoutingStats(); stats.Tiers[routing.Regular].Available != 1 || stats.InUse != 0 {
		t.Fatalf("fresh business result: %+v", stats)
	}
}
