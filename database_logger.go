package proxyinabox

import (
	"io"
	"log"
	"time"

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
	return logger.New(log.New(out, "\r\n", log.LstdFlags), logger.Config{
		SlowThreshold:             slowQueryThreshold,
		LogLevel:                  level,
		IgnoreRecordNotFoundError: !debug,
		ParameterizedQueries:      !debug,
		Colorful:                  false,
	})
}
