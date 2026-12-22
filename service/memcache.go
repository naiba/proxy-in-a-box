package service

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/naiba/proxyinabox"
	"github.com/naiba/proxyinabox/routing"
	"gorm.io/gorm"
)

const (
	proxyFailureLockThreshold = 3
	// A 15-day lock made transient public-proxy failures effectively permanent.
	// Six hours still stops hot retry loops while allowing automatic recovery.
	proxyFailureLockDuration = 6 * time.Hour
	defaultTargetFailureTTL  = 10 * time.Minute
)

var proxyRetryBackoff = [...]time.Duration{
	30 * time.Minute,
	2 * time.Hour,
	6 * time.Hour,
	24 * time.Hour,
}

func retryBackoffForFailure(failures int) time.Duration {
	if failures <= 0 {
		failures = 1
	}
	if failures > len(proxyRetryBackoff) {
		failures = len(proxyRetryBackoff)
	}
	return proxyRetryBackoff[failures-1]
}

type proxyEntry struct {
	// Protocol/IP/port are immutable for this entry. Avoid building a URI
	// for every candidate on every selection while the pool is locked.
	uri string
	p   *proxyinabox.Proxy
	n   int64
	// Guarded by proxies.l; scoped to this exact protocol/IP/port.
	lastDialFailure time.Time
	lastDialSuccess time.Time
	quarantining    bool
}

// atomicAddN 原子增加 n 字段，防止并发竞态
func (e *proxyEntry) atomicAddN(delta int64) int64 {
	return atomic.AddInt64(&e.n, delta)
}

// getN 原子读取 n 字段
func (e *proxyEntry) getN() int64 {
	return atomic.LoadInt64(&e.n)
}

// SQLite has one writer. Serialize lifecycle changes, but never hold the
// scheduling lock across SQL or while waiting to enter the writer section.
type lifecycleWriter struct {
	sync.Mutex
	waits, waitNS atomic.Int64
}

func (w *lifecycleWriter) Lock() {
	if w.TryLock() {
		return
	}
	start := time.Now()
	w.waits.Add(1)
	w.Mutex.Lock()
	w.waitNS.Add(int64(time.Since(start)))
}

func (c *MemCache) DatabaseStats() map[string]int64 {
	stats := proxyinabox.DatabaseStats()
	stats["writer_waits"] = c.failureMu.waits.Load()
	stats["writer_wait_ms"] = c.failureMu.waitNS.Load() / int64(time.Millisecond)
	return stats
}

type proxyList struct {
	l             sync.Mutex
	pl            []*proxyEntry
	getProxyIndex int
	index         map[string]struct{}
}

type targetUse struct {
	ip      string
	started time.Time
}

type domainScheduling struct {
	l              sync.Mutex
	dl             map[string][]targetUse
	targetFailures map[string]map[string]time.Time
	failureTTL     time.Duration
}

type MemCache struct {
	proxies         *proxyList
	domains         *domainScheduling
	lockedIPs       sync.Map
	proxyRetryAfter sync.Map
	failureMu       lifecycleWriter
	business        businessRouting
}

func NewMemCache() *MemCache {
	c := &MemCache{
		proxies: &proxyList{
			pl:    make([]*proxyEntry, 0),
			index: make(map[string]struct{}),
		},
		domains: &domainScheduling{
			dl:             make(map[string][]targetUse),
			targetFailures: make(map[string]map[string]time.Time),
			failureTTL:     configuredTargetFailureTTL(),
		},
	}
	c.load()
	c.gc(time.Minute * 10)
	return c
}

func configuredTargetFailureTTL() time.Duration {
	if proxyinabox.Config.Upstream.TargetFailureTTL > 0 {
		return proxyinabox.Config.Upstream.TargetFailureTTL
	}
	return defaultTargetFailureTTL
}

func (c *MemCache) load() {
	now := time.Now()
	var ps []proxyinabox.Proxy
	err := proxyinabox.DB.Where("available = ?", true).Where("ip NOT IN (?)",
		proxyinabox.DB.Table("blocked_ips").Select("ip").Where("locked_until > ?", now),
	).Find(&ps).Error
	if err != nil {
		panic(err)
	}
	var delayed []proxyinabox.Proxy
	if err := proxyinabox.DB.Select("ip", "port", "protocol", "next_verify_at").
		Where("available = ? AND next_verify_at > ?", false, now).
		Find(&delayed).Error; err != nil {
		panic(err)
	}
	for i := range delayed {
		c.proxyRetryAfter.Store(delayed[i].URI(), delayed[i].NextVerifyAt)
	}
	c.proxies.l.Lock()
	for i := range ps {
		uri := ps[i].URI()
		c.business.restoreScore(uri, ps[i].RoutingScore, now)
		c.proxies.pl = append(c.proxies.pl, &proxyEntry{p: &ps[i], uri: uri})
		c.proxies.index[uri] = struct{}{}
	}
	c.proxies.l.Unlock()
	fmt.Println("[PIAB]", "cache", "[✅]", "load", len(ps), "items!")
}

func (c *MemCache) gc(dur time.Duration) {
	ticker := time.NewTicker(dur)
	go func() {
		for range ticker.C {
			num := 0
			nowTime := time.Now()
			c.domains.l.Lock()
			for k, v := range c.domains.dl {
				c.domains.dl[k] = slices.DeleteFunc(v, func(e targetUse) bool { return nowTime.Sub(e.started) >= endpointWindow })
				num += len(v) - len(c.domains.dl[k])
				if len(c.domains.dl[k]) == 0 {
					delete(c.domains.dl, k)
					num++
				}
			}
			for target, failures := range c.domains.targetFailures {
				for proxyURI, expiresAt := range failures {
					if !nowTime.Before(expiresAt) {
						delete(failures, proxyURI)
						num++
					}
				}
				if len(failures) == 0 {
					delete(c.domains.targetFailures, target)
				}
			}
			c.domains.l.Unlock()
			c.proxies.l.Lock()
			c.business.prune(nowTime)
			c.proxies.l.Unlock()
			fmt.Println("[PIAB]", "cache GC", "[🚮]", "clean", num, "items.")
		}
	}()
}

// --- 代理池读取 ---

func (c *MemCache) RandomProxy() (string, bool) {
	c.proxies.l.Lock()
	defer c.proxies.l.Unlock()
	if len(c.proxies.pl) == 0 {
		return "", false
	}
	start := rand.IntN(len(c.proxies.pl))
	for offset := range len(c.proxies.pl) {
		e := c.proxies.pl[(start+offset)%len(c.proxies.pl)]
		if !e.quarantining {
			return e.uri, true
		}
	}
	return "", false
}

func (c *MemCache) GetProxy() (string, bool) {
	c.proxies.l.Lock()
	defer c.proxies.l.Unlock()
	for range len(c.proxies.pl) {
		if c.proxies.getProxyIndex >= len(c.proxies.pl) {
			c.proxies.getProxyIndex = 0
		}
		e := c.proxies.pl[c.proxies.getProxyIndex]
		c.proxies.getProxyIndex++
		if !e.quarantining {
			return e.uri, true
		}
	}
	return "", false
}

func (c *MemCache) ProxyLength() int {
	c.proxies.l.Lock()
	defer c.proxies.l.Unlock()
	return len(c.proxies.pl)
}

func (c *MemCache) HasProxy(proxy string) bool {
	c.proxies.l.Lock()
	defer c.proxies.l.Unlock()
	_, has := c.proxies.index[proxy]
	return has
}

func (c *MemCache) IsProxyValidationDue(proxyURI string) bool {
	retryAt, ok := c.proxyRetryAfter.Load(proxyURI)
	if !ok {
		return true
	}
	if time.Now().Before(retryAt.(time.Time)) {
		return false
	}
	c.proxyRetryAfter.CompareAndDelete(proxyURI, retryAt)
	return true
}

func (c *MemCache) GetAllProxies() []proxyinabox.Proxy {
	c.proxies.l.Lock()
	defer c.proxies.l.Unlock()
	result := make([]proxyinabox.Proxy, len(c.proxies.pl))
	for i, e := range c.proxies.pl {
		result[i] = *e.p
	}
	return result
}

// PickProxy keeps the non-owning Cache API. Forwarding uses ReserveExit.
func (c *MemCache) PickProxy(req *http.Request) (string, error) {
	exit, err := c.pickExit(req, nil, "")
	return exit.URI, err
}

func (c *MemCache) pickExit(req *http.Request, tried map[string]struct{}, want routing.Tier) (routing.Lease, error) {
	c.proxies.l.Lock()
	defer c.proxies.l.Unlock()

	length := len(c.proxies.pl)
	domain := req.Host
	if length == 0 {
		return routing.Lease{}, errors.New("There is no proxy in the proxy pool.")
	}

	candidate := make(map[string]struct{})
	if err := req.Context().Err(); err != nil {
		return routing.Lease{}, err
	}
	c.domains.l.Lock()
	defer c.domains.l.Unlock()

	now := time.Now()
	// Keep the per-target IP window independent of each endpoint's global cap.
	recent := slices.DeleteFunc(c.domains.dl[domain], func(e targetUse) bool { return now.Sub(e.started) >= endpointWindow })
	for _, use := range recent {
		candidate[use.ip] = struct{}{}
	}
	if len(recent) > 0 {
		c.domains.dl[domain] = recent
	} else {
		delete(c.domains.dl, domain)
	}

	failedForTarget := c.domains.targetFailures[domain]
	for proxyURI, expiresAt := range failedForTarget {
		if !now.Before(expiresAt) {
			delete(failedForTarget, proxyURI)
		}
	}
	if len(failedForTarget) == 0 {
		delete(c.domains.targetFailures, domain)
	}

	chosen := c.chooseExit(now, domain, candidate, failedForTarget, tried, want)
	if err := req.Context().Err(); err != nil {
		return routing.Lease{}, err
	}
	if chosen.entry == nil {
		return routing.Lease{}, fmt.Errorf("No free agent can be used:all(%d),domain(%s)", length, domain)
	}
	c.domains.dl[domain] = append(recent, targetUse{ip: chosen.entry.p.IP, started: now})
	chosen.entry.atomicAddN(1)
	if want == "" {
		return routing.Lease{URI: chosen.uri}, nil
	}
	return c.reserve(chosen, domain, now), nil
}

func (c *MemCache) MarkProxyTargetFailure(proxyURI string, target string) {
	if proxyURI == "" || target == "" {
		return
	}
	// Use pickExit's lock order. A rejected destination must not regain its
	// old preference when the target circuit expires, or affect other hosts.
	c.proxies.l.Lock()
	if h := c.business.history[proxyURI]; h != nil {
		for i, t := range h.targets {
			if t.host == target {
				h.targets[i] = targetSuccess{}
				break
			}
		}
	}
	c.domains.l.Lock()
	if c.domains.targetFailures == nil {
		c.domains.targetFailures = make(map[string]map[string]time.Time)
	}
	if c.domains.failureTTL <= 0 {
		c.domains.failureTTL = configuredTargetFailureTTL()
	}
	failures := c.domains.targetFailures[target]
	if failures == nil {
		failures = make(map[string]time.Time)
		c.domains.targetFailures[target] = failures
	}
	ttl := c.domains.failureTTL
	failures[proxyURI] = time.Now().Add(ttl)
	c.domains.l.Unlock()
	c.proxies.l.Unlock()
	fmt.Printf("[PIAB] proxy [⚠️] circuit opened for %s -> %s for %s\n", proxyURI, target, ttl)
}

// --- 代理生命周期 ---

func (c *MemCache) UpsertProxy(p proxyinabox.Proxy) error {
	c.failureMu.Lock()
	defer c.failureMu.Unlock()

	// BUG-FIX: 持锁下检查锁定状态，防止 TOCTOU 竞态。必须在锁内检查，
	// 确保 IsIPLocked 和 DB.Save 之间的时间窗口内不会被其他 goroutine 锁定。
	if c.IsIPLocked(p.IP) {
		return fmt.Errorf("%w: %s", proxyinabox.ErrIPLocked, p.IP)
	}

	// BUG-FIX: 空 protocol 统一为 "http"，否则 uniqueIndex 会将 "" 和 "http"
	// 视为不同值，导致同一 endpoint 在 DB 中产生重复记录。
	if p.Protocol == "" {
		p.Protocol = "http"
	}
	p.Available = true
	p.ConsecutiveFailures = 0
	p.NextVerifyAt = time.Time{}

	// BUG-FIX: 先查 DB 中是否已有相同 (IP, Port, Protocol) 的记录。
	// 若有则复用其主键以触发 UPDATE 而非 INSERT，避免 uniqueIndex 冲突。
	// Never accept a checkpoint supplied by a candidate or an old snapshot.
	p.RoutingScore = ""
	var existing proxyinabox.Proxy
	if err := proxyinabox.DB.Where("ip = ? AND port = ? AND protocol = ?", p.IP, p.Port, p.Protocol).First(&existing).Error; err == nil {
		p.Model = existing.Model
		if existing.Available {
			p.RoutingScore = existing.RoutingScore
		}
	} else if !errors.Is(err, gorm.ErrRecordNotFound) {
		return err
	}
	if e := proxyinabox.DB.Save(&p).Error; e != nil {
		return e
	}
	c.clearFailureLocked(p.IP)
	c.proxies.l.Lock()
	defer c.proxies.l.Unlock()
	// BUG-FIX: 只删除相同 URI 的代理，不删除同 IP 的其他端口代理，
	// 避免同一 IP 的多端口代理被误删。
	uri := p.URI()
	for i := len(c.proxies.pl) - 1; i >= 0; i-- {
		if c.proxies.pl[i].uri == uri {
			delete(c.proxies.index, uri)
			c.proxies.pl = append(c.proxies.pl[:i], c.proxies.pl[i+1:]...)
		}
	}
	c.proxies.pl = append(c.proxies.pl, &proxyEntry{p: &p, uri: uri})
	c.proxies.index[uri] = struct{}{}
	c.proxyRetryAfter.Delete(uri)
	return nil
}

func (c *MemCache) MarkVerifySuccess(p proxyinabox.Proxy, delay int64, verifyTime time.Time, deepVerified bool) {
	c.failureMu.Lock()
	defer c.failureMu.Unlock()

	if c.IsIPLocked(p.IP) {
		return
	}

	// BUG-FIX: 用显式 WHERE 定位 DB 记录，避免 p.ID 为零时 GORM 报 "WHERE conditions required"
	updates := map[string]interface{}{
		"available": true,
		// Recovery must not resurrect a checkpoint left by an older writer.
		"routing_score":        gorm.Expr("CASE WHEN available THEN routing_score END"),
		"consecutive_failures": 0,
		"delay":                delay,
		"last_verify":          verifyTime,
		"next_verify_at":       time.Time{},
	}
	if deepVerified {
		updates["last_deep_verify"] = verifyTime
	}
	result := proxyinabox.DB.Model(&proxyinabox.Proxy{}).Where("id = ?", p.ID).Updates(updates)
	if result.Error != nil {
		fmt.Printf("[PIAB] verify [❎] update proxy %s: %v\n", p.URI(), result.Error)
		return
	}
	if result.RowsAffected != 1 {
		fmt.Printf("[PIAB] verify [⚠️] proxy %s no longer exists in database\n", p.URI())
		return
	}

	// BUG-FIX: 按 URI 精确匹配内存 entry，而非按 IP 匹配后 early return。
	// 旧逻辑按 IP 匹配找到第一个就 return，同 IP 不同端口的其他 entry 的
	// LastVerify 永远不会被更新，导致 dashboard 显示超过 2h 未验证的代理。
	uri := p.URI()
	c.proxyRetryAfter.Delete(uri)
	c.clearFailureLocked(p.IP)
	c.proxies.l.Lock()
	for _, e := range c.proxies.pl {
		if e.uri == uri {
			e.p.Available = true
			e.p.ConsecutiveFailures = 0
			e.p.Delay = delay
			e.p.LastVerify = verifyTime
			e.lastDialFailure = time.Time{}
			e.p.NextVerifyAt = time.Time{}
			if deepVerified {
				e.p.LastDeepVerify = verifyTime
			}
			c.proxies.l.Unlock()
			return
		}
	}
	c.proxies.l.Unlock()

	// 验证失败会暂时从内存移除，但仍保留 SQLite 记录。定期验证随后成功时，
	// 从 DB 重新加载完整行，以保留来源、地区等元数据后恢复到缓存。
	var stored proxyinabox.Proxy
	if err := proxyinabox.DB.Where("id = ?", p.ID).First(&stored).Error; err != nil {
		fmt.Printf("[PIAB] verify [❎] reload proxy %s: %v\n", p.URI(), err)
		return
	}
	c.proxies.l.Lock()
	defer c.proxies.l.Unlock()
	c.proxies.pl = append(c.proxies.pl, &proxyEntry{p: &stored, uri: uri})
	c.proxies.index[uri] = struct{}{}
}

func (c *MemCache) MarkVerifyFailed(p proxyinabox.Proxy) int {
	c.failureMu.Lock()
	defer c.failureMu.Unlock()

	var stored proxyinabox.Proxy
	if err := proxyinabox.DB.Select("id", "consecutive_failures").Where("id = ?", p.ID).First(&stored).Error; err != nil {
		fmt.Printf("[PIAB] verify [❎] load failed proxy %s: %v\n", p.URI(), err)
		return 0
	}
	failures := stored.ConsecutiveFailures + 1
	verifyTime := time.Now()
	retryAt := verifyTime.Add(retryBackoffForFailure(failures))
	result := proxyinabox.DB.Model(&proxyinabox.Proxy{}).Where("id = ?", p.ID).Updates(map[string]interface{}{
		"available":            false,
		"routing_score":        nil,
		"consecutive_failures": failures,
		"last_verify":          verifyTime,
		"next_verify_at":       retryAt,
	})
	if result.Error != nil {
		fmt.Printf("[PIAB] verify [❎] persist failed proxy %s: %v\n", p.URI(), result.Error)
		return 0
	}
	if result.RowsAffected != 1 {
		fmt.Printf("[PIAB] verify [⚠️] failed proxy %s no longer exists in database\n", p.URI())
		return 0
	}
	c.proxyRetryAfter.Store(p.URI(), retryAt)

	c.proxies.l.Lock()
	defer c.proxies.l.Unlock()

	// BUG-FIX: 只移除验证失败的特定代理（按 URI），而非同 IP 的所有端口。
	// 旧逻辑 removeFromCacheLocked(ip) 会误删同 IP 其他正常端口的代理。
	c.removeByURIFromCacheLocked(p.URI())
	return failures
}

func (c *MemCache) MarkProxyUnavailable(proxyURI string) {
	c.quarantineEndpoint(proxyURI, time.Time{})
}

// RecordEndpointResult is called only for a successful connection or a
// proxy-side transport failure, never for a target rejection or cancellation.
// Returns true only when this call opened a new circuit.
func (c *MemCache) RecordEndpointResult(uri string, started time.Time, success bool) bool {
	return c.recordBusinessResult(uri, "", "", routing.Result{Started: started, Success: success})
}

func (c *MemCache) recordBusinessResult(uri, target string, tier routing.Tier, result routing.Result) bool {
	started := result.Started
	c.proxies.l.Lock()
	if tier != "" {
		v := c.business.activity[tier]
		if result.Success {
			v.Successes++
		} else {
			v.Failures++
		}
		c.business.activity[tier] = v
	}
	for _, entry := range c.proxies.pl {
		if entry.uri != uri || entry.quarantining {
			continue
		}
		h := c.business.endpoint(uri)
		if started.Before(h.withdrawn) {
			break
		}
		now := time.Now()
		if result.Success {
			h.observe(target, result, now)
			entry.lastDialSuccess = now
			entry.lastDialFailure = time.Time{}
		} else if !started.IsZero() && !started.Before(h.lastSuccess) && !started.Before(h.lastFailure) {
			h.observe(target, result, now)
			// A routine success during this dial resets the circuit, but does
			// not turn a failed business connection into positive evidence.
			if started.Before(entry.p.LastVerify) {
				break
			}
			if !entry.lastDialFailure.IsZero() && now.Sub(entry.lastDialFailure) <= time.Hour {
				c.proxies.l.Unlock()
				return c.quarantineEndpoint(uri, started)
			}
			entry.lastDialFailure = now
		}
		break
	}
	c.proxies.l.Unlock()
	return false
}

// Authentication failures (zero start) retain the normal quarantine policy.
// For transient failures require two separate failed dials within an hour.
func (c *MemCache) quarantineEndpoint(proxyURI string, started time.Time) bool {
	c.failureMu.Lock()
	defer c.failureMu.Unlock()

	// Recheck after acquiring the writer: recovery may have won the race.
	c.proxies.l.Lock()
	var pending *proxyEntry
	for _, entry := range c.proxies.pl {
		if entry.uri != proxyURI || entry.p.ID == 0 {
			continue
		}
		if !started.IsZero() && (entry.lastDialFailure.IsZero() || started.Before(entry.lastDialFailure) || started.Before(entry.lastDialSuccess) || started.Before(entry.p.LastVerify)) {
			break
		}
		pending = entry
		pending.quarantining = true
		break
	}
	c.proxies.l.Unlock()
	if pending == nil {
		return false
	}
	defer func() { c.proxies.l.Lock(); pending.quarantining = false; c.proxies.l.Unlock() }()
	proxyID := pending.p.ID

	var stored proxyinabox.Proxy
	if err := proxyinabox.DB.Select("id", "consecutive_failures").Where("id = ?", proxyID).First(&stored).Error; err != nil {
		fmt.Printf("[PIAB] proxy [❎] load %s for quarantine: %v\n", proxyURI, err)
		return false
	}
	failures := stored.ConsecutiveFailures + 1
	verifyTime := time.Now()
	retryAt := verifyTime.Add(retryBackoffForFailure(failures))
	if !started.IsZero() {
		// Reuse the bounded routine queue on its next sweep after cooldown.
		retryAt = verifyTime.Add(time.Minute)
	}
	result := proxyinabox.DB.Model(&proxyinabox.Proxy{}).Where("id = ?", proxyID).Updates(map[string]interface{}{
		"available":            false,
		"routing_score":        nil,
		"consecutive_failures": failures,
		"last_verify":          verifyTime,
		"next_verify_at":       retryAt,
	})
	if result.Error != nil {
		fmt.Printf("[PIAB] proxy [❎] quarantine %s: %v\n", proxyURI, result.Error)
		return false
	}
	if result.RowsAffected != 1 {
		fmt.Printf("[PIAB] proxy [⚠️] cannot quarantine missing proxy %s\n", proxyURI)
		return false
	}

	c.proxyRetryAfter.Store(proxyURI, retryAt)
	c.proxies.l.Lock()
	c.removeByURIFromCacheLocked(proxyURI)
	c.proxies.l.Unlock()
	fmt.Printf("[PIAB] proxy [⚠️] quarantined %s until %s\n", proxyURI, retryAt.Format(time.RFC3339))
	return true
}

func (c *MemCache) RecordFailure(ip string) bool {
	// BUG-FIX: 必须对同一 IP 的 read-modify-write 操作加锁，防止多个 goroutine
	// 并发读取相同的 ConsecutiveFailures 值各自 +1 写回，导致计数丢失或重复触发锁定。
	c.failureMu.Lock()
	defer c.failureMu.Unlock()

	var b proxyinabox.BlockedIP
	if err := proxyinabox.DB.Where("ip = ?", ip).First(&b).Error; err != nil {
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return false
		}
		b = proxyinabox.BlockedIP{IP: ip}
	}
	b.ConsecutiveFailures++
	locked := b.ConsecutiveFailures >= proxyFailureLockThreshold
	if locked {
		b.LockedUntil = time.Now().Add(proxyFailureLockDuration)
		// Publish the IP lock only after both changes commit together.
		err := proxyinabox.DB.Transaction(func(tx *gorm.DB) error {
			if err := tx.Model(&proxyinabox.Proxy{}).Where("ip = ?", ip).
				Updates(map[string]any{"available": false, "routing_score": nil}).Error; err != nil {
				return err
			}
			return tx.Save(&b).Error
		})
		if err != nil {
			return false
		}
		c.lockedIPs.Store(ip, b.LockedUntil)
		c.proxies.l.Lock()
		c.removeFromCacheLocked(ip)
		c.proxies.l.Unlock()
		// Dead proxies are re-verified after every lock period and fail again.
		// Logging each re-quarantine flooded the log with thousands of lines per
		// hour, so only the first quarantine of an IP is logged.
		if b.ConsecutiveFailures == proxyFailureLockThreshold {
			fmt.Printf("[PIAB] IP [🔒] %s quarantined for %s after %d consecutive health-check failures\n", ip, proxyFailureLockDuration, b.ConsecutiveFailures)
		}
	} else {
		proxyinabox.DB.Save(&b)
	}
	return locked
}

func (c *MemCache) IsIPLocked(ip string) bool {
	if v, ok := c.lockedIPs.Load(ip); ok {
		if time.Now().Before(v.(time.Time)) {
			return true
		}
		c.lockedIPs.CompareAndDelete(ip, v)
	}
	return false
}

func (c *MemCache) LoadLockedIPs() {
	var blocked []proxyinabox.BlockedIP
	proxyinabox.DB.Where("locked_until > ?", time.Now()).Find(&blocked)
	for _, b := range blocked {
		c.lockedIPs.Store(b.IP, b.LockedUntil)
	}
	if len(blocked) > 0 {
		fmt.Printf("[PIAB] loaded %d locked IPs from database\n", len(blocked))
	}
}

func (c *MemCache) CleanupStaleProxies(threshold time.Duration) {
	c.failureMu.Lock()
	defer c.failureMu.Unlock()

	cutoff := time.Now().Add(-threshold)

	var staleProxies []proxyinabox.Proxy
	if err := proxyinabox.DB.Select("ip", "port", "protocol").Where("last_verify < ? AND last_verify > ?", cutoff, time.Time{}).Find(&staleProxies).Error; err != nil {
		return
	}

	if len(staleProxies) == 0 {
		return
	}

	result := proxyinabox.DB.Unscoped().Where("last_verify < ? AND last_verify > ?", cutoff, time.Time{}).Delete(&proxyinabox.Proxy{})
	if result.Error != nil {
		fmt.Printf("[PIAB] stale cleanup [❎] error: %v\n", result.Error)
		return
	}

	stale := make(map[string]struct{}, len(staleProxies))
	for _, p := range staleProxies {
		stale[p.URI()] = struct{}{}
	}
	c.proxies.l.Lock()
	c.proxies.pl = slices.DeleteFunc(c.proxies.pl, func(entry *proxyEntry) bool {
		uri := entry.uri
		_, remove := stale[uri]
		if remove {
			c.withdrawEndpoint(uri)
		}
		return remove
	})
	c.proxies.l.Unlock()

	fmt.Printf("[PIAB] stale cleanup [🧹] removed %d proxies inactive for 6+ months\n", result.RowsAffected)
}

// --- 内部方法 ---

// removeFromCacheLocked 删除该 IP 的所有代理，调用方必须已持有 c.proxies.l 锁
func (c *MemCache) removeFromCacheLocked(ip string) {
	for i := len(c.proxies.pl) - 1; i >= 0; i-- {
		e := c.proxies.pl[i]
		if e.p.IP == ip {
			c.withdrawEndpoint(e.uri)
			c.proxies.pl = append(c.proxies.pl[:i], c.proxies.pl[i+1:]...)
		}
	}
}

// removeByURIFromCacheLocked 只删除特定 URI 的代理，调用方必须已持有 c.proxies.l 锁
func (c *MemCache) removeByURIFromCacheLocked(uri string) {
	for i := len(c.proxies.pl) - 1; i >= 0; i-- {
		if c.proxies.pl[i].uri == uri {
			c.withdrawEndpoint(uri)
			c.proxies.pl = append(c.proxies.pl[:i], c.proxies.pl[i+1:]...)
		}
	}
}

func (c *MemCache) withdrawEndpoint(uri string) {
	delete(c.proxies.index, uri)
	if h := c.business.history[uri]; h != nil {
		h.withdraw(time.Now())
	}
}

func (c *MemCache) clearFailureLocked(ip string) {
	c.lockedIPs.Delete(ip)
	proxyinabox.DB.Where("ip = ?", ip).Delete(&proxyinabox.BlockedIP{})
}
