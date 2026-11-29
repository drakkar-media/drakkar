package database

import (
	"flag"
	"fmt"
	"net"
	"net/url"
	"os"
	"testing"
	"time"
)

// TestMain makes DB-backed tests skip (rather than fail) under -short when
// DRAKKAR_TEST_DATABASE_URL is set but its Postgres is unreachable: it clears
// the variable so every test's existing "not set" t.Skip fires. Without
// -short (CI) an unreachable DB still fails the tests loudly.
func TestMain(m *testing.M) {
	flag.Parse()
	if testing.Short() {
		if dsn := os.Getenv("DRAKKAR_TEST_DATABASE_URL"); dsn != "" && !testDBReachable(dsn) {
			fmt.Fprintln(os.Stderr, "DRAKKAR_TEST_DATABASE_URL unreachable; skipping DB tests (-short)")
			os.Unsetenv("DRAKKAR_TEST_DATABASE_URL")
		}
	}
	os.Exit(m.Run())
}

func testDBReachable(dsn string) bool {
	u, err := url.Parse(dsn)
	if err != nil || u.Hostname() == "" {
		return true // let the test itself report a malformed DSN
	}
	port := u.Port()
	if port == "" {
		port = "5432"
	}
	conn, err := net.DialTimeout("tcp", net.JoinHostPort(u.Hostname(), port), 2*time.Second)
	if err != nil {
		return false
	}
	conn.Close()
	return true
}
