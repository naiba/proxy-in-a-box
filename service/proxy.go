package service

import (
	"database/sql"
	"time"

	"github.com/naiba/proxyinabox"
	"gorm.io/gorm"
)

// defaultProxyVerifyInterval keeps healthy proxies fresh without continuously
// spending bandwidth on endpoints that are already known to work.
const defaultProxyVerifyInterval = 2 * time.Hour

// VerificationPollInterval controls the scan for due work, not the lifetime
// of a healthy result. Allow two scans before treating a check as overdue.
const VerificationPollInterval = 5 * time.Minute
const verificationGrace = 2 * VerificationPollInterval

const dueProxyCondition = "(available = ? AND last_verify < ?) OR (available = ? AND next_verify_at <= ?)"

func proxyVerifyInterval() time.Duration {
	if proxyinabox.Config.Verification.Interval > 0 {
		return proxyinabox.Config.Verification.Interval
	}
	return defaultProxyVerifyInterval
}

// ProxyService reads persisted verification state.
type ProxyService struct {
	DB *gorm.DB
}

// MaintenanceStats describes endpoints waiting for a periodic health check.
// Locked IPs are excluded from due counts, just as in GetUnVerified.
type MaintenanceStats struct {
	HealthyDue         int64 `json:"healthy_due"`
	QuarantinedReady   int64 `json:"quarantined_ready"`
	QuarantinedWaiting int64 `json:"quarantined_waiting"`
	OldestDueSeconds   int64 `json:"oldest_due_seconds"`
	Overdue            int64 `json:"overdue"`
}

func (ps *ProxyService) GetMaintenanceStats() (MaintenanceStats, error) {
	return ps.maintenanceStatsAt(time.Now())
}

func (ps *ProxyService) maintenanceStatsAt(now time.Time) (MaintenanceStats, error) {
	var stats MaintenanceStats
	interval := proxyVerifyInterval()
	// Count waiting and ready retries from the same snapshot, even when a
	// verifier is moving endpoints between the two states concurrently.
	err := ps.DB.Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&proxyinabox.Proxy{}).Where("available = ?", false).
			Count(&stats.QuarantinedWaiting).Error; err != nil {
			return err
		}
		rows, err := tx.Model(&proxyinabox.Proxy{}).
			Select("available, last_verify, next_verify_at, proxies.updated_at, locked_until").
			Joins("LEFT JOIN blocked_ips ON blocked_ips.ip = proxies.ip").
			Where(dueProxyCondition, true, now.Add(-interval), false, now).
			Where("locked_until IS NULL OR locked_until <= ?", now).Rows()
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var available bool
			var last, retry, updated, unlock sql.NullTime
			if err := rows.Scan(&available, &last, &retry, &updated, &unlock); err != nil {
				return err
			}
			due := retry.Time
			if available {
				stats.HealthyDue++
				due = last.Time
				if !due.IsZero() {
					due = due.Add(interval)
				}
			} else {
				stats.QuarantinedReady++
				stats.QuarantinedWaiting--
			}
			// A zero timestamp means immediately eligible, not overdue since
			// year one. An IP lock delays eligibility even after the retry date.
			if due.IsZero() {
				due = updated.Time
			}
			if unlock.Time.After(due) {
				due = unlock.Time
			}
			if !due.IsZero() {
				age := now.Sub(due)
				stats.OldestDueSeconds = max(stats.OldestDueSeconds, int64(age/time.Second))
				if age >= verificationGrace {
					stats.Overdue++
				}
			}
		}
		return rows.Err()
	}, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return MaintenanceStats{}, err
	}
	return stats, nil
}

// GetUnVerified get un verified proxies
func (ps *ProxyService) GetUnVerified() (p []proxyinabox.Proxy, e error) {
	// BUG-FIX: 必须包含 protocol 字段，否则所有代理在重新验证时 Protocol 为空，
	// Proxy.URI() 会将其默认为 http，导致 SOCKS 代理被当作 HTTP 代理验证必然失败
	now := time.Now()
	e = ps.DB.Select("ip,port,id,protocol,available,last_verify,last_deep_verify,consecutive_failures,next_verify_at").
		Where(dueProxyCondition, true, now.Add(-proxyVerifyInterval()), false, now).
		Where("ip NOT IN (?)",
			ps.DB.Table("blocked_ips").Select("ip").Where("locked_until > ?", now),
		).
		Find(&p).Error
	return
}

func (ps *ProxyService) IsUnVerified(p proxyinabox.Proxy) (bool, error) {
	var count int64
	now := time.Now()
	err := ps.DB.Model(&proxyinabox.Proxy{}).
		Where("id = ?", p.ID).
		Where(dueProxyCondition, true, now.Add(-proxyVerifyInterval()), false, now).
		// A single-row refresh should probe the IP primary key, not build a
		// temporary set of every locked address for each verification job.
		Where("NOT EXISTS (SELECT 1 FROM blocked_ips WHERE blocked_ips.ip = proxies.ip AND locked_until > ?)", now).
		Count(&count).Error
	return count > 0, err
}
