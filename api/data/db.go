package data

import (
	"fmt"
	"sync"

	"github.com/alfg/openencoder/api/config"
	"github.com/alfg/openencoder/api/logging"
	"github.com/jmoiron/sqlx"

	_ "github.com/lib/pq" // Postgres driver.
)

const driverName = "postgres"

var (
	log = logging.Log

	// dsnOverride lets tests and local tooling point the data layer at a
	// dedicated Postgres (real service or equivalent). When empty the DSN is
	// built from the loaded config, matching the production wiring.
	dsnOverride string
	dsnMu       sync.RWMutex

	// connectionFormat builds the libpq keyword/value DSN used by the
	// original service configuration.
	connectionFormat = "host=%s port=%d user=%s password=%s dbname=%s sslmode=disable"
)

// SetConnectionString overrides the Postgres DSN used by ConnectDB. It is
// intended for tests and local tooling; pass "" to restore config-driven
// connections.
func SetConnectionString(dsn string) {
	dsnMu.Lock()
	defer dsnMu.Unlock()
	dsnOverride = dsn
}

// ConnectionString returns the active DSN (test override or config-derived).
func ConnectionString() string {
	dsnMu.RLock()
	override := dsnOverride
	dsnMu.RUnlock()
	if override != "" {
		return override
	}
	c := config.Get()
	return fmt.Sprintf(connectionFormat, c.DatabaseHost, c.DatabasePort,
		c.DatabaseUser, c.DatabasePassword, c.DatabaseName)
}

// ConnectDB opens a new Postgres connection pool. Every repository helper
// owns and closes the handle it receives, preserving the original per-call
// lifecycle while returning errors instead of panicking when the database
// is unavailable.
func ConnectDB() (*sqlx.DB, error) {
	db, err := sqlx.Connect(driverName, ConnectionString())
	if err != nil {
		log.WithError(err).Error("failed to connect to database")
		return nil, err
	}
	db.SetMaxOpenConns(10)
	db.SetMaxIdleConns(2)
	return db, nil
}
