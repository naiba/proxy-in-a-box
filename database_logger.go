package proxyinabox

import (
	"context"
	"errors"
	"io"
	"log"
	"strings"
	"sync/atomic"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

const slowQueryThreshold = 200 * time.Millisecond

// newDatabaseLogger returns the GORM logger.
//
// GORM's default logger reported every "record not found" as an error. The
// first health-check failure of a proxy looks up a blocked_ips row that does
// not exist yet, which is the normal path, so the log filled with errors and
// SQL that were not errors. Outside debug mode, missing records are not
// logged and query values are withheld; real query errors and slow queries
// are still logged without colour codes. Debug mode logs every query with
// its values.
func newDatabaseLogger(out io.Writer, debug bool) logger.Interface {
	level := logger.Warn
	if debug {
		level = logger.Info
	}
	base := logger.New(log.New(out, "\r\n", log.LstdFlags), logger.Config{
		SlowThreshold:             slowQueryThreshold,
		LogLevel:                  level,
		IgnoreRecordNotFoundError: !debug,
		ParameterizedQueries:      !debug,
		Colorful:                  false,
	})
	return databaseLogger{Interface: base, metrics: &databaseActivity}
}

type databaseLogger struct {
	logger.Interface
	metrics *databaseCounters
}

func (l databaseLogger) LogMode(level logger.LogLevel) logger.Interface {
	l.Interface = l.Interface.LogMode(level)
	return l
}

func (l databaseLogger) ParamsFilter(ctx context.Context, sql string, params ...any) (string, []any) {
	return l.Interface.(gorm.ParamsFilter).ParamsFilter(ctx, sql, params...)
}

type databaseCounters struct {
	slow, busy, readErrors, writeErrors, longestNS atomic.Int64
}

var databaseActivity databaseCounters

func (l databaseLogger) Trace(ctx context.Context, begin time.Time, fc func() (string, int64), err error) {
	elapsed := time.Since(begin)
	m := l.metrics
	if elapsed >= slowQueryThreshold {
		m.slow.Add(1)
	}
	for old := m.longestNS.Load(); int64(elapsed) > old; old = m.longestNS.Load() {
		if m.longestNS.CompareAndSwap(old, int64(elapsed)) {
			break
		}
	}
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		// Extended SQLite error codes have the primary code in the low byte.
		var sqliteErr interface{ Code() int }
		if errors.As(err, &sqliteErr) {
			switch sqliteErr.Code() & 255 {
			case 5, 6:
				m.busy.Add(1)
			}
		}
		sql, rows := fc()
		fc = func() (string, int64) { return sql, rows }
		verb, _, _ := strings.Cut(strings.TrimSpace(sql), " ")
		switch strings.ToUpper(verb) {
		case "SELECT", "PRAGMA", "EXPLAIN":
			m.readErrors.Add(1)
		default:
			m.writeErrors.Add(1)
		}
	}
	l.Interface.Trace(ctx, begin, fc, err)
}

// DatabaseStats reads counters only. It never runs SQL on a congested pool.
func DatabaseStats() map[string]int64 {
	m := &databaseActivity
	stats := map[string]int64{"slow_queries": m.slow.Load(), "busy_errors": m.busy.Load(), "read_errors": m.readErrors.Load(), "write_errors": m.writeErrors.Load(), "longest_query_ms": m.longestNS.Load() / int64(time.Millisecond)}
	if pool, err := DB.DB(); err == nil {
		s := pool.Stats()
		stats["pool_waits"] = s.WaitCount
		stats["pool_wait_ms"] = s.WaitDuration.Milliseconds()
	}
	return stats
}
