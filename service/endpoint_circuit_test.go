package service

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/naiba/proxyinabox"
)

func TestEndpointCircuitIsolationAndRecovery(t *testing.T) {
	db := setupTestDB(t)
	c := newTestCache(t)
	ps := ProxyService{DB: db}
	p := proxyinabox.Proxy{IP: "192.0.2.1", Port: "8080", Protocol: "http", LastVerify: time.Now(), Source: "feed"}
	other := p
	other.Port = "8081"
	socks := p
	socks.Protocol = "socks5"
	for _, endpoint := range []proxyinabox.Proxy{p, other, socks} {
		if err := c.UpsertProxy(endpoint); err != nil {
			t.Fatal(err)
		}
	}
	uri := p.URI()
	failed := func() bool { return c.RecordEndpointResult(uri, time.Now(), false) }
	if failed() || !c.HasProxy(uri) {
		t.Fatal("first failure must not quarantine")
	}
	if c.RecordEndpointResult(uri, time.Now(), true) || failed() {
		t.Fatal("successful connection did not reset failure streak")
	}
	c.proxies.pl[0].lastDialFailure = time.Now().Add(-time.Hour - time.Second)
	if failed() {
		t.Fatal("expired failure opened circuit")
	}
	start := time.Now()
	if !failed() {
		t.Fatal("second failure did not open circuit")
	}
	if c.ProxyLength() != 2 || c.HasProxy(uri) || !c.HasProxy(other.URI()) || !c.HasProxy(socks.URI()) || c.IsIPLocked(p.IP) || c.IsProxyValidationDue(uri) || failed() {
		t.Fatal("circuit not isolated to protocol/IP/port")
	}
	var row proxyinabox.Proxy
	if err := db.Where("ip=? AND port=? AND protocol=?", p.IP, p.Port, p.Protocol).First(&row).Error; err != nil {
		t.Fatal(err)
	}
	if row.Available || row.NextVerifyAt.Before(start.Add(time.Minute)) || row.NextVerifyAt.After(time.Now().Add(time.Minute)) || row.ConsecutiveFailures != 1 {
		t.Fatalf("early recheck not persisted: %+v", row)
	}
	var count int64
	if err := db.Model(&proxyinabox.BlockedIP{}).Where("ip=?", p.IP).Count(&count).Error; err != nil || count != 0 {
		t.Fatalf("IP penalty: %d %v", count, err)
	}
	reloaded := newTestCache(t)
	reloaded.load()
	if reloaded.HasProxy(uri) || reloaded.IsProxyValidationDue(uri) || reloaded.ProxyLength() != 2 {
		t.Fatal("circuit lost across reload")
	}
	if due, err := ps.GetUnVerified(); err != nil || len(due) != 0 {
		t.Fatalf("cooldown bypassed: %v %v", due, err)
	}
	if err := db.Model(&row).Update("next_verify_at", time.Now().Add(-time.Second)).Error; err != nil {
		t.Fatal(err)
	}
	due, err := ps.GetUnVerified()
	if err != nil || len(due) != 1 || due[0].URI() != uri {
		t.Fatalf("wrong recheck: %v %v", due, err)
	}
	reloaded.MarkVerifySuccess(due[0], 1, time.Now(), true)
	if !reloaded.HasProxy(uri) || !reloaded.IsProxyValidationDue(uri) || reloaded.ProxyLength() != 3 {
		t.Fatal("healthy endpoint not restored")
	}
	if reloaded.RecordEndpointResult(uri, start, false) || reloaded.RecordEndpointResult(uri, time.Now(), false) {
		t.Fatal("late failure before recovery applied")
	}
	if err := db.First(&row, row.ID).Error; err != nil || !row.Available || row.ConsecutiveFailures != 0 || !row.NextVerifyAt.IsZero() {
		t.Fatalf("recovery not persisted: %+v %v", row, err)
	}
}

func TestOverlappingEndpointFailuresCoalesce(t *testing.T) {
	setupTestDB(t)
	c := newTestCache(t)
	p := proxyinabox.Proxy{IP: "192.0.2.20", Port: "8080", Protocol: "http", LastVerify: time.Now()}
	if err := c.UpsertProxy(p); err != nil {
		t.Fatal(err)
	}
	var group sync.WaitGroup
	var opened atomic.Int64
	wave := func() {
		started := time.Now()
		for range 32 {
			group.Go(func() {
				if c.RecordEndpointResult(p.URI(), started, false) {
					opened.Add(1)
				}
			})
		}
		group.Wait()
	}
	wave()
	if opened.Load() != 0 || !c.HasProxy(p.URI()) {
		t.Fatal("one concurrent wave opened a circuit")
	}
	wave()
	if opened.Load() != 1 || c.HasProxy(p.URI()) {
		t.Fatalf("circuit openings: %d", opened.Load())
	}
	if c.RecordEndpointResult(p.URI(), time.Now(), true) || c.HasProxy(p.URI()) {
		t.Fatal("late upstream success bypassed recheck")
	}
}

func TestLockedUpsertReturnsSentinel(t *testing.T) {
	c := newTestCache(t)
	p := proxyinabox.Proxy{IP: "192.0.2.9", Port: "8080"}
	c.lockedIPs.Store(p.IP, time.Now().Add(time.Hour))
	if err := c.UpsertProxy(p); !errors.Is(err, proxyinabox.ErrIPLocked) || c.ProxyLength() != 0 {
		t.Fatalf("locked upsert = %v", err)
	}
}
