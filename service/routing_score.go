package service

import (
	"encoding/json"
	"fmt"
	"math"
	"time"

	"github.com/naiba/proxyinabox"
	"gorm.io/gorm"
)

const RoutingScoreInterval = 30 * time.Second

type routingScoreStats struct {
	Restored    int       `json:"restored"`
	Invalid     int       `json:"invalid"`
	SaveErrors  int       `json:"save_errors"`
	LastSavedAt time.Time `json:"last_saved_at,omitzero"`
}

// Persist observations, not the derived tier. Leases, rate limits, circuit
// streaks, request counters and destination history belong to one process.
type routingScore struct {
	Version     int           `json:"version"`
	Wins        float64       `json:"wins"`
	Losses      float64       `json:"losses"`
	TCP         time.Duration `json:"tcp_ns"`
	Handshake   time.Duration `json:"handshake_ns"`
	LastSuccess time.Time     `json:"last_success,omitzero"`
	LastFailure time.Time     `json:"last_failure,omitzero"`
}

func (h *endpointHistory) score(now time.Time) routingScore {
	if h == nil || !h.updated.After(h.withdrawn) || now.Sub(h.updated) >= historyLifetime {
		return routingScore{}
	}
	return routingScore{Version: 1, Wins: h.wins, Losses: h.losses, TCP: h.tcp, Handshake: h.handshake,
		LastSuccess: h.lastSuccess.UTC(), LastFailure: h.lastFailure.UTC()}
}

// observe clears lastFailure on success. Its nonzero value therefore always
// identifies the latest sample. Retain the original timestamp so downtime
// counts exactly once toward decay and the demotion window.
func (s routingScore) observedAt() time.Time {
	if !s.LastFailure.IsZero() {
		return s.LastFailure
	}
	return s.LastSuccess
}

func (s routingScore) valid(now time.Time) bool {
	// The 7/8 discount bounds the combined weight by the geometric sum 8.
	if s.Version != 1 || s.Wins < 0 || s.Losses < 0 || s.Wins+s.Losses > 8+1e-9 ||
		s.TCP < 0 || s.Handshake < 0 || s.TCP > math.MaxInt64-s.Handshake ||
		s.observedAt().IsZero() || s.observedAt().After(now) {
		return false
	}
	if s.LastSuccess.IsZero() && (s.Wins != 0 || s.TCP != 0 || s.Handshake != 0) {
		return false
	}
	if s.LastFailure.IsZero() {
		return s.Wins >= 1
	}
	return s.Losses >= 1 && !s.LastFailure.Before(s.LastSuccess)
}

func (b *businessRouting) restoreScore(uri, raw string, now time.Time) {
	if raw == "" {
		return
	}
	var s routingScore
	if json.Unmarshal([]byte(raw), &s) != nil || !s.valid(now) {
		b.scores.Invalid++
		return
	}
	if now.Sub(s.observedAt()) >= historyLifetime {
		return
	}
	h := b.endpoint(uri)
	h.updated = s.observedAt()
	h.wins, h.losses = s.Wins, s.Losses
	h.tcp, h.handshake = s.TCP, s.Handshake
	h.lastSuccess, h.lastFailure = s.LastSuccess, s.LastFailure
	b.scores.Restored++
}

type scoreCheckpoint struct {
	proxy *proxyinabox.Proxy
	score routingScore
	raw   string
}

// FlushRoutingScores serializes with lifecycle writes, including withdrawal.
// The scheduler lock protects just the snapshot and publication, never JSON
// encoding or SQLite. New observations during a write differ from the saved
// snapshot and will be picked up at the next checkpoint.
func (c *MemCache) FlushRoutingScores() error {
	c.failureMu.Lock()
	defer c.failureMu.Unlock()

	c.proxies.l.Lock()
	now := time.Now()
	var snapshots []scoreCheckpoint
	for _, entry := range c.proxies.pl {
		score := c.business.history[entry.uri].score(now)
		if score.Version != 0 || entry.p.RoutingScore != "" {
			snapshots = append(snapshots, scoreCheckpoint{proxy: entry.p, score: score})
		}
	}
	c.proxies.l.Unlock()

	changes, err := saveRoutingScores(snapshots)
	c.proxies.l.Lock()
	defer c.proxies.l.Unlock()
	if err != nil {
		c.business.scores.SaveErrors++
		return err
	}
	if len(changes) > 0 {
		for _, change := range changes {
			change.proxy.RoutingScore = change.raw
		}
		c.business.scores.LastSavedAt = time.Now().UTC()
	}
	return nil
}

func saveRoutingScores(snapshots []scoreCheckpoint) ([]scoreCheckpoint, error) {
	changes := snapshots[:0]
	for _, snap := range snapshots {
		if snap.score.Version != 0 {
			data, err := json.Marshal(snap.score)
			if err != nil {
				return nil, err
			}
			snap.raw = string(data)
		}
		if snap.raw != snap.proxy.RoutingScore {
			changes = append(changes, snap)
		}
	}
	if len(changes) == 0 {
		return nil, nil
	}
	err := proxyinabox.DB.Transaction(func(tx *gorm.DB) error {
		for _, change := range changes {
			p := change.proxy
			// Do not touch updated_at: it is used to age unscheduled checks.
			result := tx.Model(&proxyinabox.Proxy{}).Where("id = ? AND available = ?", p.ID, true).
				UpdateColumn("routing_score", change.raw)
			if result.Error != nil {
				return result.Error
			}
			if result.RowsAffected != 1 {
				return fmt.Errorf("score checkpoint: missing available proxy %d", p.ID)
			}
		}
		return nil
	})
	return changes, err
}
