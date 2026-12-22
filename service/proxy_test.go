package service

import (
	"testing"
	"time"

	"github.com/naiba/proxyinabox"
)

func TestGetUnVerified_ExcludesBlockedIPs(t *testing.T) {
	db := setupTestDB(t)

	db.Create(&proxyinabox.Proxy{
		IP: "1.1.1.1", Port: "8080", Protocol: "http", Source: "test",
		LastVerify: time.Now().Add(-3 * time.Hour),
	})
	db.Create(&proxyinabox.Proxy{
		IP: "2.2.2.2", Port: "8080", Protocol: "http", Source: "test",
		LastVerify: time.Now().Add(-3 * time.Hour),
	})
	db.Create(&proxyinabox.BlockedIP{
		IP:                  "2.2.2.2",
		ConsecutiveFailures: 3,
		LockedUntil:         time.Now().Add(24 * time.Hour),
	})

	ps := &ProxyService{DB: db}
	proxies, err := ps.GetUnVerified()
	if err != nil {
		t.Fatalf("GetUnVerified error: %v", err)
	}

	for _, p := range proxies {
		if p.IP == "2.2.2.2" {
			t.Error("blocked IP 2.2.2.2 should be excluded from unverified list")
		}
	}
	found := false
	for _, p := range proxies {
		if p.IP == "1.1.1.1" {
			found = true
		}
	}
	if !found {
		t.Error("non-blocked IP 1.1.1.1 should be in unverified list")
	}
}

func TestGetUnVerified_RecentlyVerifiedExcluded(t *testing.T) {
	db := setupTestDB(t)

	db.Create(&proxyinabox.Proxy{
		IP: "3.3.3.3", Port: "8080", Protocol: "http", Source: "test",
		LastVerify: time.Now(),
	})

	ps := &ProxyService{DB: db}
	proxies, err := ps.GetUnVerified()
	if err != nil {
		t.Fatalf("GetUnVerified error: %v", err)
	}

	for _, p := range proxies {
		if p.IP == "3.3.3.3" {
			t.Error("recently verified proxy should not be in unverified list")
		}
	}
}

func TestGetUnVerified_IncludesUnavailableProxyWhenRetryIsDue(t *testing.T) {
	db := setupTestDB(t)
	p := proxyinabox.Proxy{
		IP: "3.3.3.4", Port: "8080", Protocol: "http", Source: "test",
		LastVerify: time.Now().Add(-time.Hour),
	}
	if err := db.Create(&p).Error; err != nil {
		t.Fatalf("create proxy: %v", err)
	}
	if err := db.Model(&p).Update("available", false).Error; err != nil {
		t.Fatalf("mark unavailable: %v", err)
	}

	proxies, err := (&ProxyService{DB: db}).GetUnVerified()
	if err != nil {
		t.Fatalf("GetUnVerified error: %v", err)
	}
	if len(proxies) != 1 || proxies[0].ID != p.ID {
		t.Fatalf("GetUnVerified = %#v, want quarantined proxy ID %d", proxies, p.ID)
	}
}

func TestGetUnVerified_DefersUnavailableProxyUntilNextRetry(t *testing.T) {
	db := setupTestDB(t)
	p := proxyinabox.Proxy{
		IP: "3.3.3.5", Port: "8080", Protocol: "http", Source: "test",
		Available: false, LastVerify: time.Now().Add(-24 * time.Hour),
		NextVerifyAt: time.Now().Add(time.Hour),
	}
	if err := db.Create(&p).Error; err != nil {
		t.Fatalf("create proxy: %v", err)
	}
	if err := db.Model(&p).Update("available", false).Error; err != nil {
		t.Fatalf("mark unavailable: %v", err)
	}

	proxies, err := (&ProxyService{DB: db}).GetUnVerified()
	if err != nil {
		t.Fatalf("GetUnVerified error: %v", err)
	}
	if len(proxies) != 0 {
		t.Fatalf("GetUnVerified = %#v, want no proxy before next retry", proxies)
	}
}

func TestGetUnVerified_UsesConfiguredHealthyInterval(t *testing.T) {
	previousConfig := proxyinabox.Config
	proxyinabox.Config.Verification.Interval = 4 * time.Hour
	t.Cleanup(func() { proxyinabox.Config = previousConfig })

	db := setupTestDB(t)
	for _, p := range []proxyinabox.Proxy{
		{IP: "3.3.3.6", Port: "8080", Protocol: "http", LastVerify: time.Now().Add(-3 * time.Hour)},
		{IP: "3.3.3.7", Port: "8080", Protocol: "http", LastVerify: time.Now().Add(-5 * time.Hour)},
	} {
		if err := db.Create(&p).Error; err != nil {
			t.Fatalf("create proxy: %v", err)
		}
	}

	proxies, err := (&ProxyService{DB: db}).GetUnVerified()
	if err != nil {
		t.Fatalf("GetUnVerified error: %v", err)
	}
	if len(proxies) != 1 || proxies[0].IP != "3.3.3.7" {
		t.Fatalf("GetUnVerified = %#v, want only the proxy older than 4h", proxies)
	}
}

func TestGetMaintenanceStats_MatchesEligibleProxiesAndLocks(t *testing.T) {
	previousConfig := proxyinabox.Config
	proxyinabox.Config.Verification.Interval = 4 * time.Hour
	t.Cleanup(func() { proxyinabox.Config = previousConfig })

	db := setupTestDB(t)
	now := time.Now()
	proxies := []proxyinabox.Proxy{
		{IP: "1.1.1.1", Port: "8080", Protocol: "http", LastVerify: now.Add(-5 * time.Hour)}, // healthy due
		{IP: "1.1.1.2", Port: "8080", Protocol: "http", LastVerify: now.Add(-3 * time.Hour)}, // healthy fresh
		{IP: "1.1.1.3", Port: "8080", Protocol: "http", LastVerify: now.Add(-5 * time.Hour)}, // healthy locked
		{IP: "1.1.1.4", Port: "8080", Protocol: "http", NextVerifyAt: now.Add(-time.Minute)}, // quarantined due
		{IP: "1.1.1.5", Port: "8080", Protocol: "http", NextVerifyAt: now.Add(time.Hour)},    // retry deferred
		{IP: "1.1.1.6", Port: "8080", Protocol: "http", NextVerifyAt: now.Add(-time.Minute)}, // retry locked
	}
	for i := range proxies {
		if err := db.Create(&proxies[i]).Error; err != nil {
			t.Fatalf("create proxy: %v", err)
		}
		if i >= 3 {
			if err := db.Model(&proxies[i]).Update("available", false).Error; err != nil {
				t.Fatalf("quarantine proxy: %v", err)
			}
		}
	}
	for _, ip := range []string{"1.1.1.3", "1.1.1.6"} {
		if err := db.Create(&proxyinabox.BlockedIP{IP: ip, LockedUntil: now.Add(time.Hour)}).Error; err != nil {
			t.Fatalf("lock IP: %v", err)
		}
	}
	ps := &ProxyService{DB: db}
	stats, err := ps.GetMaintenanceStats()
	if err != nil {
		t.Fatal(err)
	}
	if stats.HealthyDue != 1 || stats.QuarantinedReady != 1 || stats.QuarantinedWaiting != 2 {
		t.Fatalf("maintenance stats = %+v, want healthy=1 ready=1 waiting=2", stats)
	}
	eligible, err := ps.GetUnVerified()
	if err != nil || len(eligible) != 2 {
		t.Fatalf("eligible proxies = %v, err = %v; want 2", eligible, err)
	}
}

func TestMaintenanceAgeStartsWhenVerificationBecomesEligible(t *testing.T) {
	previous := proxyinabox.Config.Verification.Interval
	const interval = 4 * time.Hour
	proxyinabox.Config.Verification.Interval = interval
	t.Cleanup(func() { proxyinabox.Config.Verification.Interval = previous })
	now := time.Date(2026, time.January, 2, 12, 0, 0, 0, time.UTC)
	cutoff := now.Add(-10 * time.Minute)
	for _, tc := range []struct {
		name                string
		healthy             bool
		last, retry, unlock time.Time
		want                MaintenanceStats
	}{
		{name: "healthy at exact freshness boundary", healthy: true, last: now.Add(-interval)},
		{name: "healthy within grace", healthy: true, last: cutoff.Add(-interval + time.Nanosecond), want: MaintenanceStats{HealthyDue: 1, OldestDueSeconds: 599}},
		{name: "healthy missed two scans", healthy: true, last: cutoff.Add(-interval), want: MaintenanceStats{HealthyDue: 1, OldestDueSeconds: 600, Overdue: 1}},
		{name: "retry due now", retry: now, want: MaintenanceStats{QuarantinedReady: 1}},
		{name: "retry deferred", retry: now.Add(time.Minute), want: MaintenanceStats{QuarantinedWaiting: 1}},
		{name: "retry missed two scans", retry: cutoff, want: MaintenanceStats{QuarantinedReady: 1, OldestDueSeconds: 600, Overdue: 1}},
		{name: "locked retry", retry: cutoff, unlock: now.Add(time.Second), want: MaintenanceStats{QuarantinedWaiting: 1}},
		{name: "just unlocked", retry: cutoff, unlock: now, want: MaintenanceStats{QuarantinedReady: 1}},
		{name: "recently unlocked healthy", healthy: true, last: cutoff.Add(-interval), unlock: now.Add(-time.Minute), want: MaintenanceStats{HealthyDue: 1, OldestDueSeconds: 60}},
		{name: "retry later than unlock", retry: cutoff, unlock: cutoff.Add(-time.Hour), want: MaintenanceStats{QuarantinedReady: 1, OldestDueSeconds: 600, Overdue: 1}},
		{name: "unscheduled retry", want: MaintenanceStats{QuarantinedReady: 1, OldestDueSeconds: 30}},
		{name: "never checked", healthy: true, want: MaintenanceStats{HealthyDue: 1, OldestDueSeconds: 30}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := setupTestDB(t)
			p := proxyinabox.Proxy{IP: "192.0.2.45", Port: "8080", Protocol: "http", LastVerify: tc.last, NextVerifyAt: tc.retry}
			p.UpdatedAt = now.Add(-30 * time.Second)
			if err := db.Create(&p).Error; err != nil {
				t.Fatal(err)
			}
			if !tc.healthy {
				if err := db.Model(&p).UpdateColumn("available", false).Error; err != nil {
					t.Fatal(err)
				}
			}
			if !tc.unlock.IsZero() {
				if err := db.Create(&proxyinabox.BlockedIP{IP: p.IP, LockedUntil: tc.unlock}).Error; err != nil {
					t.Fatal(err)
				}
			}
			ps := ProxyService{DB: db}
			if got, err := ps.maintenanceStatsAt(now); err != nil || got != tc.want {
				t.Fatalf("got %+v, error %v; want %+v", got, err, tc.want)
			}
		})
	}
}

func TestMaintenanceSnapshotRecoveryAndQueryFailure(t *testing.T) {
	db := setupTestDB(t)
	ps := ProxyService{DB: db}
	now := time.Now()
	p := proxyinabox.Proxy{IP: "192.0.2.31", Port: "8080", Protocol: "http", LastVerify: now.Add(-proxyVerifyInterval() - 15*time.Minute)}
	if err := db.Create(&p).Error; err != nil {
		t.Fatal(err)
	}
	retry := proxyinabox.Proxy{IP: p.IP, Port: "8081", Protocol: "http", NextVerifyAt: now.Add(-time.Minute)}
	if err := db.Create(&retry).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&retry).Update("available", false).Error; err != nil {
		t.Fatal(err)
	}
	check := func(want MaintenanceStats) {
		t.Helper()
		if got, err := ps.maintenanceStatsAt(now); err != nil || got != want {
			t.Fatalf("got %+v error %v; want %+v", got, err, want)
		}
	}
	check(MaintenanceStats{HealthyDue: 1, QuarantinedReady: 1, OldestDueSeconds: 900, Overdue: 1})
	if err := db.Model(&p).Update("last_verify", now).Error; err != nil {
		t.Fatal(err)
	}
	check(MaintenanceStats{QuarantinedReady: 1, OldestDueSeconds: 60})
	if err := db.Delete(&retry).Error; err != nil {
		t.Fatal(err)
	}
	check(MaintenanceStats{})
	if err := db.Migrator().DropTable(&proxyinabox.BlockedIP{}); err != nil {
		t.Fatal(err)
	}
	if got, err := ps.maintenanceStatsAt(now); err == nil || got != (MaintenanceStats{}) {
		t.Fatalf("failed query returned partial stats: %+v, %v", got, err)
	}
}

func TestIsUnVerified_RefreshesCurrentState(t *testing.T) {
	db := setupTestDB(t)
	p := proxyinabox.Proxy{
		IP: "4.4.4.4", Port: "8080", Protocol: "http", Source: "test",
		LastVerify: time.Now().Add(-3 * time.Hour),
	}
	if err := db.Create(&p).Error; err != nil {
		t.Fatalf("create proxy: %v", err)
	}

	ps := &ProxyService{DB: db}
	stale, err := ps.IsUnVerified(p)
	if err != nil {
		t.Fatalf("IsUnVerified error: %v", err)
	}
	if !stale {
		t.Fatal("stale proxy should be unverified")
	}

	if err := db.Model(&proxyinabox.Proxy{}).Where("id = ?", p.ID).Update("last_verify", time.Now()).Error; err != nil {
		t.Fatalf("refresh proxy: %v", err)
	}
	stale, err = ps.IsUnVerified(p)
	if err != nil {
		t.Fatalf("IsUnVerified after refresh error: %v", err)
	}
	if stale {
		t.Fatal("fresh proxy should not be unverified")
	}
}
