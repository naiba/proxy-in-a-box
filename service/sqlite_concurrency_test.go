package service

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/naiba/proxyinabox"
	"gorm.io/gorm"
)

func openVerificationDatabase(t *testing.T) *gorm.DB {
	t.Helper()
	previous, dir := proxyinabox.DB, proxyinabox.DataDir
	t.Cleanup(func() { proxyinabox.DB, proxyinabox.DataDir = previous, dir })
	proxyinabox.Init(filepath.Join(t.TempDir(), "pb.yaml"))
	pool, err := proxyinabox.DB.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := pool.Close(); err != nil {
			t.Error(err)
		}
	})
	if pool.Stats().MaxOpenConnections != 8 {
		t.Fatal(pool.Stats())
	}
	for range 3 {
		conn, err := pool.Conn(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		var mode string
		var timeout int
		if err := conn.QueryRowContext(t.Context(), "PRAGMA journal_mode").Scan(&mode); err != nil || mode != "wal" {
			t.Fatalf("mode=%q err=%v", mode, err)
		}
		if err := conn.QueryRowContext(t.Context(), "PRAGMA busy_timeout").Scan(&timeout); err != nil || timeout != 1500 {
			t.Fatalf("busy timeout=%d err=%v", timeout, err)
		}
	}
	return proxyinabox.DB
}

func TestVerificationReadersAndWriter(t *testing.T) {
	db := openVerificationDatabase(t)
	cache := newTestCache(t)
	service := ProxyService{DB: db}
	endpoint := proxyinabox.Proxy{IP: "192.0.2.10", Port: "443", Protocol: "https", LastVerify: time.Now().Add(-24 * time.Hour)}
	if err := cache.UpsertProxy(endpoint); err != nil {
		t.Fatal(err)
	}
	endpoint = cache.GetAllProxies()[0]
	// Hold a read snapshot across a committed update; the writer must not wait
	// for it, and the snapshot should still return the old value.
	tx := db.Begin()
	defer tx.Rollback()
	var before, after proxyinabox.Proxy
	if err := tx.First(&before, endpoint.ID).Error; err != nil {
		t.Fatal(err)
	}
	cache.MarkVerifySuccess(endpoint, 77, time.Now(), true)
	if err := tx.First(&after, endpoint.ID).Error; err != nil || after.Delay != before.Delay || after.Delay == 77 {
		t.Fatalf("inconsistent snapshot: %+v %v", after, err)
	}
	if err := tx.Rollback().Error; err != nil {
		t.Fatal(err)
	}
	if err := db.First(&after, endpoint.ID).Error; err != nil || after.Delay != 77 {
		t.Fatalf("write not committed: %+v %v", after, err)
	}
	stats := cache.DatabaseStats()
	var writers sync.WaitGroup
	for i := range 8 {
		writers.Go(func() {
			for j := range 15 {
				p := proxyinabox.Proxy{IP: fmt.Sprintf("198.51.100.%d", i+1), Port: fmt.Sprint(8000 + j), Protocol: "http", LastVerify: time.Now().Add(-24 * time.Hour)}
				if err := cache.UpsertProxy(p); err != nil {
					t.Error(err)
					return
				}
				if err := db.Where("ip=? AND port=?", p.IP, p.Port).First(&p).Error; err != nil {
					t.Error(err)
					return
				}
				if due, err := service.IsUnVerified(p); err != nil || !due {
					t.Errorf("missing due endpoint: %v %v", due, err)
					return
				}
				cache.MarkVerifySuccess(p, 10, time.Now(), false)
				if n := cache.MarkVerifyFailed(p); n != 1 {
					t.Errorf("failures=%d", n)
					return
				}
				if _, err := service.GetMaintenanceStats(); err != nil {
					t.Error(err)
					return
				}
			}
		})
	}
	writers.Wait()
	totals, err := service.GetMaintenanceStats()
	if err != nil || totals.QuarantinedWaiting != 120 || totals.QuarantinedReady != 0 || totals.HealthyDue != 0 || cache.ProxyLength() != 1 {
		t.Fatalf("maintenance=%+v cache=%d err=%v", totals, cache.ProxyLength(), err)
	}
	end := cache.DatabaseStats()
	for _, key := range []string{"read_errors", "write_errors", "busy_errors"} {
		if stats[key] != end[key] {
			t.Fatalf("database error: %v -> %v", stats, end)
		}
	}
	t.Logf("concurrent writer/reader counters: %v", end)
}

func TestStalledQuarantineDoesNotBlockScheduling(t *testing.T) {
	db := openVerificationDatabase(t)
	cache := newTestCache(t)
	first := proxyinabox.Proxy{IP: "192.0.2.11", Port: "8080", Protocol: "http"}
	second := first
	second.IP = "192.0.2.12"
	for _, p := range []proxyinabox.Proxy{first, second} {
		if err := cache.UpsertProxy(p); err != nil {
			t.Fatal(err)
		}
	}
	entered, release := make(chan struct{}), make(chan struct{})
	if err := db.Callback().Update().Before("gorm:update").Register("hold_quarantine_write", func(tx *gorm.DB) { close(entered); <-release }); err != nil {
		t.Fatal(err)
	}
	var group sync.WaitGroup
	defer group.Wait()
	defer close(release)
	group.Go(func() { cache.MarkProxyUnavailable(first.URI()) })
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("quarantine did not start")
	}
	picked := make(chan string, 1)
	group.Go(func() {
		uri, err := cache.PickProxy(httptest.NewRequest(http.MethodGet, "http://example.org", nil))
		if err != nil {
			t.Error(err)
		}
		for _, pick := range []func() (string, bool){cache.GetProxy, cache.RandomProxy} {
			if picked, ok := pick(); !ok || picked != second.URI() {
				t.Errorf("returned pending endpoint: %q %v", picked, ok)
			}
		}
		picked <- uri
	})
	select {
	case got := <-picked:
		if got != second.URI() {
			t.Errorf("selected pending quarantine %s", got)
		}
	case <-time.After(time.Second):
		t.Error("scheduling blocked by database")
	}
}

func TestQuarantineRollbackOnBusyWriter(t *testing.T) {
	db := openVerificationDatabase(t)
	cache := newTestCache(t)
	p := proxyinabox.Proxy{IP: "192.0.2.7", Port: "8080", Protocol: "http"}
	if err := cache.UpsertProxy(p); err != nil {
		t.Fatal(err)
	}
	stats := cache.DatabaseStats()
	tx := db.Begin()
	defer tx.Rollback()
	if err := tx.Exec("UPDATE proxies SET delay=11").Error; err != nil {
		t.Fatal(err)
	}
	cache.MarkProxyUnavailable(p.URI())
	if err := tx.Rollback().Error; err != nil {
		t.Fatal(err)
	}
	end := cache.DatabaseStats()
	if end["busy_errors"] != stats["busy_errors"]+1 || end["write_errors"] != stats["write_errors"]+1 || end["slow_queries"] <= stats["slow_queries"] {
		t.Fatalf("unreported busy writer: %v -> %v", stats, end)
	}
	if !cache.IsProxyValidationDue(p.URI()) || !cache.HasProxy(p.URI()) {
		t.Fatal("failed quarantine published")
	}
	if uri, err := cache.PickProxy(httptest.NewRequest(http.MethodGet, "http://example.org", nil)); err != nil || uri != p.URI() {
		t.Fatalf("rollback: %s %v", uri, err)
	}
	cache.MarkProxyUnavailable(p.URI())
	if cache.HasProxy(p.URI()) || cache.IsProxyValidationDue(p.URI()) {
		t.Fatal("retry did not quarantine")
	}
}

func TestVerificationLockLookupFollowsStoredIP(t *testing.T) {
	db := setupTestDB(t)
	service := ProxyService{DB: db}
	p := proxyinabox.Proxy{IP: "192.0.2.15", Port: "8080", Protocol: "http", LastVerify: time.Now().Add(-24 * time.Hour)}
	if err := db.Create(&p).Error; err != nil {
		t.Fatal(err)
	}
	lock := proxyinabox.BlockedIP{IP: p.IP, LockedUntil: time.Now().Add(time.Minute)}
	if err := db.Create(&lock).Error; err != nil {
		t.Fatal(err)
	}
	p.IP = ""
	if due, err := service.IsUnVerified(p); err != nil || due {
		t.Fatalf("locked: %v %v", due, err)
	}
	lock.LockedUntil = time.Now().Add(-time.Minute)
	if err := db.Save(&lock).Error; err != nil {
		t.Fatal(err)
	}
	if due, err := service.IsUnVerified(p); err != nil || !due {
		t.Fatalf("unlocked: %v %v", due, err)
	}
}

func TestPreferFreshEndpointAndAllowFallback(t *testing.T) {
	setupTestDB(t)
	cache := newTestCache(t)
	p := proxyinabox.Proxy{IP: "192.0.2.1", Port: "8080", Protocol: "http"}
	q := p
	q.IP = "192.0.2.2"
	for _, endpoint := range []proxyinabox.Proxy{p, q} {
		if err := cache.UpsertProxy(endpoint); err != nil {
			t.Fatal(err)
		}
	}
	cache.RecordEndpointResult(p.URI(), time.Now(), false)
	req := httptest.NewRequest(http.MethodGet, "http://example.org", nil)
	ctx, cancel := context.WithCancel(req.Context())
	cancel()
	if _, err := cache.PickProxy(req.WithContext(ctx)); err != context.Canceled {
		t.Fatalf("canceled pick: %v", err)
	}
	for _, want := range []string{q.URI(), p.URI()} {
		if got, err := cache.PickProxy(req); err != nil || got != want {
			t.Fatalf("got %s %v want %s", got, err, want)
		}
	}
	cache.RecordEndpointResult(p.URI(), time.Now(), true)
	if got, err := cache.PickProxy(httptest.NewRequest(http.MethodGet, "http://example.net", nil)); err != nil || got != p.URI() {
		t.Fatalf("recovered endpoint: %s %v", got, err)
	}
}
