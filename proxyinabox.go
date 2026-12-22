package proxyinabox

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

// DB instance
var DB *gorm.DB

// CI cache instance
var CI Cache

// Conf config struct
type Conf struct {
	Debug bool
	Redis struct {
		Host string
		Port string
		Pass string
		Db   int
	}
	Sys struct {
		Name              string
		ProxyVerifyWorker int `mapstructure:"proxy_verify_worker"`
	}
	Moli struct {
		Bin string `mapstructure:"bin"`
	} `mapstructure:"moli"`
	// Upstream controls how requests are attempted through proxies selected from
	// the pool. Zero values use the safe defaults defined by the MITM package.
	Upstream struct {
		MaxAttempts           int           `mapstructure:"max_attempts"`
		ConnectTimeout        time.Duration `mapstructure:"connect_timeout"`
		HandshakeTimeout      time.Duration `mapstructure:"handshake_timeout"`
		ResponseHeaderTimeout time.Duration `mapstructure:"response_header_timeout"`
		RequestTimeout        time.Duration `mapstructure:"request_timeout"`
		TargetFailureTTL      time.Duration `mapstructure:"target_failure_ttl"`
		TotalTimeout          time.Duration `mapstructure:"total_timeout"`
		HedgeDelay            time.Duration `mapstructure:"hedge_delay"`
	} `mapstructure:"upstream"`
	// Verification controls candidate and recurring health checks. Zero values use the
	// conservative defaults defined by the crawler and service packages.
	Verification struct {
		Interval               time.Duration `mapstructure:"interval"`
		CandidateTimeout       time.Duration `mapstructure:"candidate_timeout"`
		DeepCheckInterval      time.Duration `mapstructure:"deep_check_interval"`
		Retries                int           `mapstructure:"retries"`
		ResponseBodyLimit      int64         `mapstructure:"response_body_limit"`
		MaxAttemptsPerSecond   int           `mapstructure:"max_attempts_per_second"`
		AttemptBurst           int           `mapstructure:"attempt_burst"`
		RoutineReservedWorkers int           `mapstructure:"routine_reserved_workers"`
	} `mapstructure:"verification"`
	// SourceFetch controls downloads of proxy lists. Source documents are
	// fetched directly by default: routing them through an untrusted free proxy
	// makes a healthy source wait behind a failing proxy and can corrupt the
	// returned list. Proxy fallback remains opt-in for installations that need
	// it for reachability.
	SourceFetch struct {
		ProxyFallback         bool          `mapstructure:"proxy_fallback"`
		Retries               int           `mapstructure:"retries"`
		Timeout               time.Duration `mapstructure:"timeout"`
		ResponseBodyLimit     int64         `mapstructure:"response_body_limit"`
		MaxCandidatesPerFetch int           `mapstructure:"max_candidates_per_fetch"`
	} `mapstructure:"source_fetch"`
	// EnableMITM 是否启用 HTTPS 中间人解密，默认 false（关闭时走 TCP 隧道透传，客户端无需关闭 TLS 验证）
	EnableMITM bool `mapstructure:"enable_mitm"`
}

// Config system config
var Config Conf

var DataDir string

// Init init system
func Init(configFilePath string) {
	DataDir = filepath.Dir(configFilePath)
	initDB()
}

func initDB() {
	path, err := filepath.Abs(filepath.Join(DataDir, "proxyinabox.db"))
	if err != nil {
		panic(err)
	}
	// WAL is persistent. Set it once, not on every reader checkout. Connection-
	// local pragmas belong in the DSN so the whole pool gets the same settings.
	dsn := url.URL{Scheme: "file", Path: filepath.ToSlash(path), RawQuery: "_pragma=busy_timeout(1500)&_pragma=synchronous(NORMAL)"}
	DB, err = gorm.Open(sqlite.Open(dsn.String()), &gorm.Config{Logger: newDatabaseLogger(os.Stdout, Config.Debug)})
	if err != nil {
		panic(err)
	}
	pool, err := DB.DB()
	if err != nil {
		panic(err)
	}
	pool.SetMaxOpenConns(8)
	pool.SetMaxIdleConns(4)
	var mode string
	if err := DB.Raw("PRAGMA journal_mode=WAL").Scan(&mode).Error; err != nil {
		panic(fmt.Errorf("enable SQLite WAL: %w", err))
	}
	if mode != "wal" {
		panic(fmt.Errorf("expected SQLite WAL, got %q", mode))
	}
	if err := migrateDB(DB); err != nil {
		panic(fmt.Errorf("migrate database: %w", err))
	}
}

func migrateDB(db *gorm.DB) error {
	return db.Transaction(func(tx *gorm.DB) error {
		migrator := tx.Migrator()
		hadNextVerifyAt := false
		hadLastDeepVerify := false
		if !migrator.HasTable(&Proxy{}) {
			if err := migrator.CreateTable(&Proxy{}); err != nil {
				return err
			}
		} else {
			// Only add missing columns. Rebuilding a legacy SQLite table to
			// change column types can silently omit columns added via ALTER.
			stmt := &gorm.Statement{DB: tx}
			if err := stmt.Parse(&Proxy{}); err != nil {
				return err
			}
			var columns []string
			if err := tx.Raw("SELECT lower(name) FROM pragma_table_info('proxies')").Scan(&columns).Error; err != nil {
				return err
			}
			hadNextVerifyAt = slices.Contains(columns, "next_verify_at")
			hadLastDeepVerify = slices.Contains(columns, "last_deep_verify")
			for _, column := range stmt.Schema.DBNames {
				if !slices.Contains(columns, column) {
					if err := migrator.AddColumn(&Proxy{}, column); err != nil {
						return fmt.Errorf("add proxies.%s: %w", column, err)
					}
				}
			}

			// Deduplicate before creating the endpoint index, treating a blank
			// legacy protocol as HTTP when deciding which row is newest.
			if err := tx.Exec(`DELETE FROM proxies WHERE id IN (
					SELECT id FROM (
						SELECT id, ROW_NUMBER() OVER (
							PARTITION BY ip, port, COALESCE(NULLIF(protocol, ''), 'http')
							ORDER BY CASE WHEN deleted_at IS NULL THEN 0 ELSE 1 END, id DESC
						) AS duplicate_number
						FROM proxies
					) AS ranked_proxies
					WHERE duplicate_number > 1
				)`).Error; err != nil {
				return fmt.Errorf("deduplicate legacy proxies: %w", err)
			}
			if err := tx.Unscoped().Model(&Proxy{}).
				Where("protocol = '' OR protocol IS NULL").
				Update("protocol", "http").Error; err != nil {
				return fmt.Errorf("normalize legacy proxy protocols: %w", err)
			}
			for _, index := range stmt.Schema.ParseIndexes() {
				if !migrator.HasIndex(&Proxy{}, index.Name) {
					if err := migrator.CreateIndex(&Proxy{}, index.Name); err != nil {
						return err
					}
				}
			}
		}

		if err := tx.AutoMigrate(&BlockedIP{}); err != nil {
			return err
		}
		// Avoid a thundering herd on the first startup after introducing retry
		// scheduling. Existing quarantined rows wait for the initial 30-minute
		// window instead of all being tested immediately.
		if !hadNextVerifyAt {
			if err := tx.Model(&Proxy{}).
				Where("available = ?", false).
				Update("next_verify_at", time.Now().Add(30*time.Minute)).Error; err != nil {
				return fmt.Errorf("schedule legacy quarantined proxies: %w", err)
			}
		}
		// Every successful verification in the previous release included the TLS
		// integrity probe, so last_verify is a safe seed for last_deep_verify.
		if !hadLastDeepVerify {
			if err := tx.Model(&Proxy{}).
				Where("last_verify > ?", time.Time{}).
				Update("last_deep_verify", gorm.Expr("last_verify")).Error; err != nil {
				return fmt.Errorf("seed legacy deep verification times: %w", err)
			}
		}
		return nil
	})
}
