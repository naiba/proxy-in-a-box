package proxyinabox

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

const loggedProxyIP = "198.51.100.23"

func traceDatabaseQuery(t *testing.T, databaseLogger logger.Interface, queryErr error) {
	t.Helper()
	filter, ok := databaseLogger.(gorm.ParamsFilter)
	if !ok {
		t.Fatal("database logger must implement gorm.ParamsFilter so query values can be withheld")
	}
	sql, vars := filter.ParamsFilter(context.Background(), "SELECT * FROM `blocked_ips` WHERE ip = ? LIMIT 1", loggedProxyIP)
	explained := logger.ExplainSQL(sql, nil, `"`, vars...)
	databaseLogger.Trace(context.Background(), time.Now(), func() (string, int64) { return explained, 0 }, queryErr)
}

// The first health-check failure of a proxy finds no blocked_ips row. That is
// the normal path, not an error, so it must not be logged.
func TestDatabaseLoggerSkipsMissingRecords(t *testing.T) {
	var out bytes.Buffer
	traceDatabaseQuery(t, newDatabaseLogger(&out, false), gorm.ErrRecordNotFound)
	if out.Len() != 0 {
		t.Fatalf("a missing record must not be logged, got %q", out.String())
	}
}

func TestDatabaseLoggerReportsQueryErrorsWithoutValues(t *testing.T) {
	var out bytes.Buffer
	traceDatabaseQuery(t, newDatabaseLogger(&out, false), errors.New("database is locked"))
	logged := out.String()
	if !strings.Contains(logged, "database is locked") || !strings.Contains(logged, "`blocked_ips`") {
		t.Fatalf("query errors must still be logged with the statement, got %q", logged)
	}
	if strings.Contains(logged, loggedProxyIP) {
		t.Fatalf("logs must not contain query values outside debug mode, got %q", logged)
	}
	if strings.Contains(logged, "\x1b[") {
		t.Fatalf("container logs must not contain terminal colour codes, got %q", logged)
	}
}

func TestDatabaseLoggerShowsEveryQueryWithValuesInDebugMode(t *testing.T) {
	var out bytes.Buffer
	traceDatabaseQuery(t, newDatabaseLogger(&out, true), nil)
	if !strings.Contains(out.String(), loggedProxyIP) {
		t.Fatalf("debug mode must log every query with its values, got %q", out.String())
	}
}

// initDB must install the logger: the first failure of a proxy looks up a
// blocked_ips row that does not exist yet.
func TestInitDBDoesNotLogMissingBlockedIPRecords(t *testing.T) {
	originalDB, originalDataDir, originalDebug := DB, DataDir, Config.Debug
	t.Cleanup(func() { DB, DataDir, Config.Debug = originalDB, originalDataDir, originalDebug })
	DataDir, Config.Debug = t.TempDir(), false

	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	originalStdout := os.Stdout
	os.Stdout = writer
	initDB()
	os.Stdout = originalStdout

	var blocked BlockedIP
	if err := DB.Where("ip = ?", loggedProxyIP).First(&blocked).Error; !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatalf("test setup: want a missing record, got %v", err)
	}
	if err := DB.Exec("SELECT * FROM no_such_table").Error; err == nil {
		t.Fatal("test setup: want a query error")
	}
	writer.Close()
	logged, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(logged), "record not found") {
		t.Fatalf("a missing record was logged: %q", logged)
	}
	if !strings.Contains(string(logged), "no_such_table") {
		t.Fatalf("initDB must log through newDatabaseLogger on os.Stdout (GORM's default logger writes to the stdout of program start), and a real query error must still be logged; got %q", logged)
	}
}
