package crawler

import (
	"context"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/naiba/proxyinabox"
)

func setupCandidateQueue(t *testing.T, limit int, names ...string) {
	t.Helper()
	cache, oldLimit := proxyinabox.CI, proxyinabox.Config.SourceFetch.MaxCandidatesPerFetch
	statuses, counters, failures := sourceStatuses, sourceCandidateCounters.bySource, candidateFailures
	proxyinabox.CI = &testCache{}
	proxyinabox.Config.SourceFetch.MaxCandidatesPerFetch = limit
	sourceStatuses = make([]SourceStatus, len(names))
	for i, name := range names {
		sourceStatuses[i].Name = name
	}
	sourceCandidateCounters.bySource = make(map[string]*sourceCandidateCounter)
	candidateFailures = newCandidateFailureCache()
	queuedCandidates.Clear()
	queuedCandidateCount.Store(0)
	t.Cleanup(func() {
		proxyinabox.CI, proxyinabox.Config.SourceFetch.MaxCandidatesPerFetch = cache, oldLimit
		sourceStatuses, sourceCandidateCounters.bySource, candidateFailures = statuses, counters, failures
		queuedCandidates.Clear()
		queuedCandidateCount.Store(0)
	})
}

func candidateList(source string, first, count int) candidateBatch {
	b := candidateBatch{source: source}
	for i := range count {
		b.proxies = append(b.proxies, proxyinabox.Proxy{IP: "192.0.2.1", Port: fmt.Sprint(first + i), Protocol: "http"})
	}
	return b
}

type candidateWriteCache struct {
	testCache
	err error
}

func (c *candidateWriteCache) UpsertProxy(proxyinabox.Proxy) error { return c.err }

func TestCandidateWriteLockIsNotPersistenceFailure(t *testing.T) {
	setupCandidateQueue(t, 1, "feed")
	p := candidateList("feed", 8080, 1).proxies[0]
	p.Source = "feed"
	cache := &candidateWriteCache{err: fmt.Errorf("upsert: %w", proxyinabox.ErrIPLocked)}
	proxyinabox.CI = cache
	locked, failed := runtimeMetrics.skipIPLocked.Load(), runtimeMetrics.failPersistence.Load()
	saveVerifiedCandidate(1, p)
	if runtimeMetrics.skipIPLocked.Load() != locked+1 || runtimeMetrics.failPersistence.Load() != failed || sourceCandidateSnapshot(p.Source).RecentChecks != 0 {
		t.Fatal("concurrent IP lock recorded as a failed check or write")
	}
	cache.err = fmt.Errorf("database write failed")
	saveVerifiedCandidate(1, p)
	cache.err = nil
	saveVerifiedCandidate(1, p)
	s := sourceCandidateSnapshot(p.Source)
	if s.Failure != 1 || s.Success != 1 || runtimeMetrics.failPersistence.Load() != failed+1 || runtimeMetrics.skipIPLocked.Load() != locked+1 {
		t.Fatalf("write outcomes: %+v", s)
	}
}

func TestCandidateLimitsIndependentOfYield(t *testing.T) {
	setupCandidateQueue(t, 10, "active", "quiet")
	for range 256 {
		for _, source := range []string{"active", "quiet"} {
			recordSourceCandidateAttempt(source)
			recordSourceCandidateResult(source, source == "active")
		}
	}
	var q candidateQueue
	q = q.refresh(candidateList("active", 1000, 50))
	q = q.refresh(candidateList("quiet", 2000, 50))
	for _, source := range []string{"active", "quiet"} {
		stats := sourceCandidateSnapshot(source)
		if stats.CurrentLimit != 10 || stats.Admitted != 10 || stats.Pending != 10 || stats.Capped != 40 {
			t.Fatalf("%s admission: %+v", source, stats)
		}
	}
	if stats := GetRuntimeStats(); stats.CandidateQueue != 20 || stats.CandidateQueueCap != 20 || stats.QueuedDedupEntries != 20 {
		t.Fatalf("unexpected queue metrics: %+v", stats)
	}
	for i := range 20 {
		if got, want := q[0].proxies[0].Source, []string{"active", "quiet"}[i%2]; got != want {
			t.Fatalf("turn %d: got %q want %q", i, got, want)
		}
		releaseQueuedCandidate(q[0].proxies[0].URI())
		q = q.sent()
	}
	if len(q) != 0 || GetRuntimeStats().CandidateQueue != 0 || queuedCandidateCount.Load() != 0 {
		t.Fatal("queue did not drain")
	}
	for range 3 {
		recordSourceCandidateAttempt("quiet")
		recordSourceCandidateResult("quiet", true)
	}
	if stats := sourceCandidateSnapshot("quiet"); stats.RecentChecks != 256 || stats.RecentSuccess != 3 || stats.Checks != 259 || stats.CurrentLimit != 10 {
		t.Fatalf("rolling stats: %+v", stats)
	}
}

func TestCandidateRefreshReleasesOnlyUnsentReservations(t *testing.T) {
	setupCandidateQueue(t, 3, "first", "second")
	var q candidateQueue
	q = q.refresh(candidateList("first", 8080, 2))
	q = q.refresh(candidateList("second", 8080, 3))
	if len(q) != 2 || sourceCandidateSnapshot("second").Duplicate != 2 || len(q[1].proxies) != 1 {
		t.Fatalf("cross-source duplicates admitted: %+v", q)
	}
	inFlight, unsent := q[0].proxies[0], q[0].proxies[1]
	q = q.sent()
	q = q.refresh(candidateBatch{source: "first", proxies: []proxyinabox.Proxy{inFlight, unsent, unsent}})
	if len(q) != 2 || q[0].source != "second" || len(q[1].proxies) != 1 || q[1].proxies[0].URI() != unsent.URI() {
		t.Fatalf("refresh reordered or duplicated work: %+v", q)
	}
	if stats := sourceCandidateSnapshot("first"); stats.Duplicate != 2 || stats.Superseded != 1 || stats.Pending != 1 {
		t.Fatalf("replacement accounting: %+v", stats)
	}
	q = q.refresh(candidateBatch{source: "first"})
	if _, ok := queuedCandidates.Load(unsent.URI()); ok || len(q) != 1 || queuedCandidateCount.Load() != 2 {
		t.Fatal("empty refresh retained old pending endpoints")
	}
	if _, ok := queuedCandidates.Load(inFlight.URI()); !ok {
		t.Fatal("refresh released a worker's reservation")
	}
	releaseQueuedCandidate(inFlight.URI())
	q = q.refresh(candidateBatch{source: "second"})
	if len(q) != 0 || queuedCandidateCount.Load() != 0 {
		t.Fatal("stale reservations")
	}
}

func TestCandidateAdmissionPreservesFiltering(t *testing.T) {
	setupCandidateQueue(t, 0, "feed")
	if configuredMaxCandidatesPerFetch() != 200 {
		t.Fatal("wrong default limit")
	}
	proxyinabox.Config.SourceFetch.MaxCandidatesPerFetch = 10001
	if configuredMaxCandidatesPerFetch() != 10000 {
		t.Fatal("missing upper limit")
	}
	batch := candidateList("feed", 3128, 1)
	uri := batch.proxies[0].URI()
	candidateFailures.recordFailure(uri, 1, time.Now())
	var q candidateQueue
	q = q.refresh(batch)
	proxyinabox.CI = &testCache{hasProxy: true}
	q = q.refresh(batch)
	if !candidateFailures.isDue(uri, time.Now()) {
		t.Fatal("cached proxy did not clear backoff")
	}
	proxyinabox.CI = &testCache{locked: true}
	q = q.refresh(batch)
	if len(q) != 0 || queuedCandidateCount.Load() != 0 || sourceCandidateSnapshot("feed").Filtered != 3 {
		t.Fatal("blocked, cached or backed-off candidate admitted")
	}
}

func TestCandidateSaturationPreservesRoutineCapacity(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		previousShared, previousCandidates := validationSlots, candidateSlots
		previousReserved := proxyinabox.Config.Verification.RoutineReservedWorkers
		defer func() {
			validationSlots, candidateSlots = previousShared, previousCandidates
			proxyinabox.Config.Verification.RoutineReservedWorkers = previousReserved
		}()
		proxyinabox.Config.Verification.RoutineReservedWorkers = 0
		const workers = 32
		reserved := configuredRoutineReservedWorkers(workers)
		if reserved != 6 || configuredRoutineReservedWorkers(1) != 0 {
			t.Fatalf("unexpected reservation: %d", reserved)
		}
		validationSlots = make(chan struct{}, workers)
		candidateSlots = make(chan struct{}, workers-reserved)
		release := make(chan struct{})
		for range workers {
			go func() {
				candidates := acquireCandidateSlot()
				shared := acquireValidationSlot()
				<-release
				releaseValidationSlot(shared)
				releaseCandidateSlot(candidates)
			}()
		}
		synctest.Wait()
		if len(validationSlots) != 26 || len(candidateSlots) != 26 {
			t.Fatalf("candidate slots %d, shared %d", len(candidateSlots), len(validationSlots))
		}
		for range reserved {
			acquireValidationSlot()
		}
		if len(validationSlots) != workers {
			t.Fatalf("routine unable to use reserved slots: %d", len(validationSlots))
		}
		for range reserved {
			releaseValidationSlot(validationSlots)
		}
		close(release)
		synctest.Wait()
		if len(validationSlots) != 0 || len(candidateSlots) != 0 {
			t.Fatal("validation slots leaked")
		}
	})
}

func TestFetchCadenceWithBlockedValidators(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		setupCandidateQueue(t, 2, "periodic", "other")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		jobs := make(chan proxyinabox.Proxy)
		updates := make(chan candidateBatch)
		go dispatchCandidates(ctx, updates, jobs)
		start := time.Now()
		go fetchSource(ctx, Source{Name: "periodic", Type: "script", Interval: "5m", Script: `sleep(1500); return {{ip='192.0.2.3', port=8080}, {ip='192.0.2.4', port=8080}}`}, 0, updates)
		time.Sleep(2 * time.Second)
		synctest.Wait()
		updates <- candidateList("other", 1080, 1)
		synctest.Wait()
		if stats := GetRuntimeStats(); stats.CandidateQueue != 3 || stats.QueuedDedupEntries != 3 {
			t.Fatalf("initial snapshot: %+v", stats)
		}
		// Leave jobs unread across three refreshes. The original source keeps its turn.
		time.Sleep(15 * time.Minute)
		synctest.Wait()
		status := GetSourceStatuses()[0]
		if !status.LastFetch.Equal(start.Add(15*time.Minute+1500*time.Millisecond)) || status.Candidate.Superseded != 6 || status.Candidate.Pending != 2 || queuedCandidateCount.Load() != 3 {
			t.Fatalf("fetch blocked or backlog grew: %+v, reserved=%d", status, queuedCandidateCount.Load())
		}
		for _, want := range []string{"periodic", "other"} {
			p := <-jobs
			if p.Source != want {
				t.Fatalf("next source=%s, want %s", p.Source, want)
			}
			releaseQueuedCandidate(p.URI())
		}
		cancel()
		synctest.Wait()
		if queuedCandidateCount.Load() != 0 || GetRuntimeStats().CandidateQueue != 0 {
			t.Fatal("dispatcher left unsent reservations on cancellation")
		}
	})
}
