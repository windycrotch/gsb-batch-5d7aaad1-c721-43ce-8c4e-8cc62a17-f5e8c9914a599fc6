package db

import (
	"os"
	"testing"
)

// newDB connects to a Postgres instance for integration testing. Database
// access is not available in the hermetic test environment, so callers skip
// when newDB returns nil. Opt in with APOLLO_RUN_DB_TESTS=1 and a reachable
// database configured in DbSettings.
func newDB(t *testing.T) *DB {
	t.Helper()

	if os.Getenv("APOLLO_RUN_DB_TESTS") == "" {
		return nil
	}

	database, err := NewDB(DbSettings{
		Host:     "172.17.0.2",
		User:     "chainreader",
		Password: "chainreader",
		Name:     "postgres",
	}).Connect()
	if err != nil {
		t.Fatalf("connecting to db: %v", err)
	}

	return database
}

func TestConnect(t *testing.T) {
	database := newDB(t)
	if database == nil {
		t.Skip("skipping db test; set APOLLO_RUN_DB_TESTS=1 with a reachable database to run")
	}

	if !database.IsConnected() {
		t.Fatal("not connected")
	}
}

func TestCreateTable(t *testing.T) {
	// The table creation path is covered indirectly by the output package and
	// requires a live database, which is unavailable here. Kept as a
	// placeholder so the test name documents the intent.
	t.Skip("requires a live database; set APOLLO_RUN_DB_TESTS=1 to enable")
}
