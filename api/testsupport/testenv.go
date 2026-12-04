// Package testsupport provides shared harnesses for the cancel/restart
// transition tests: a real Postgres schema (the same scripts shipped in
// scripts/, or an equivalent idempotent DDL) and a Redis queue double
// (miniredis) or a real Redis when OPENENCODER_TEST_REDIS_ADDR is set.
//
// The state rules under test always run through the real HTTP handlers
// (api/server registerRoutes) and the real worker entry
// ((*worker.Context).SendJob); this package only supplies infrastructure.
package testsupport

import (
	"context"
	"database/sql"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alfg/openencoder/api/config"
	"github.com/alfg/openencoder/api/data"
	"github.com/alicebob/miniredis/v2"
	"github.com/gocraft/work"
	"github.com/gomodule/redigo/redis"
	"github.com/jmoiron/sqlx"
	"golang.org/x/crypto/bcrypt"

	_ "github.com/lib/pq"
)

// Default local test services provisioned for this task:
//
//	docker run -d --name oe-test-pg -e POSTGRES_USER=oe -e POSTGRES_PASSWORD=oe \
//	  -e POSTGRES_DB=oe_test -p 55433:5432 postgres:17-alpine
//	docker run -d --name oe-test-redis -p 6380:6379 redis:7-alpine
const (
	defaultAdminDSN = "postgres://oe:oe@127.0.0.1:55433/postgres?sslmode=disable"
	defaultPGHost   = "127.0.0.1"
	defaultPGPort   = 55433
	defaultPGUser   = "oe"
	defaultPGPass   = "oe"
)

// TestAdminPassword is the bcrypt password seeded for the test admin.
const TestAdminPassword = "password123"

// Setting key constants (mirror api/types setting names used by the worker).
const (
	TypesStorageDriver = "STORAGE_DRIVER"
	TypesS3Streaming   = "S3_STREAMING"
	TypesSlackWebhook  = "SLACK_WEBHOOK"
)

// DBEnv is a connected, migrated test database environment.
type DBEnv struct {
	T    *testing.T
	DB   *sqlx.DB
	DSN  string
	Name string
}

var schemaOnce sync.Map // database name -> *schemaBootstrap

type schemaBootstrap struct {
	err error
}

// SetupConfig configures the global config used by handlers/worker under
// test. It must be called before exercising those entry points.
func SetupConfig(t *testing.T) {
	t.Helper()
	config.C.JWTKey = "openencoder-test-jwt-secret"
	config.C.WorkerNamespace = "openencoder_test"
	config.C.WorkerJobName = "encode"
	config.C.WorkDirectory = t.TempDir()
	config.C.RedisHost = "127.0.0.1"
	config.C.RedisPort = 6380
}

// NewDBEnv provisions an isolated Postgres database for the test package
// (name derived from pkgName), applies the shipped SQL scripts once, and
// points the data layer at it. It skips the test when Postgres is
// unreachable so the suite remains runnable in environments without
// services; the pure rule tests in api/jobflow run regardless.
func NewDBEnv(t *testing.T, pkgName string) *DBEnv {
	t.Helper()
	SetupConfig(t)

	if dsn := os.Getenv("OPENENCODER_TEST_DSN"); dsn != "" {
		db, err := sqlx.Connect("postgres", dsn)
		if err != nil {
			t.Skipf("Postgres unavailable at OPENENCODER_TEST_DSN: %v", err)
		}
		if err := applyEmbeddedSchema(db); err != nil {
			t.Fatalf("apply embedded schema: %v", err)
		}
		data.SetConnectionString(dsn)
		env := &DBEnv{T: t, DB: db, DSN: dsn, Name: "external"}
		env.Reset()
		t.Cleanup(func() { _ = db.Close() })
		return env
	}

	ensureLocalPostgres(t)

	adminDB, err := sqlx.Connect("postgres", defaultAdminDSN)
	if err != nil {
		t.Skipf("local test Postgres not reachable at %s: %v; start scripts/run-test-services.sh or set OPENENCODER_TEST_DSN",
			defaultAdminDSN, err)
	}
	defer adminDB.Close()

	// The shipped schema grants ownership to role postgres; ensure it exists
	// (the oe container bootstraps with POSTGRES_USER=oe; the image also
	// creates the default postgres role, but be explicit).
	if _, err := adminDB.Exec(`DO $$ BEGIN
		IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname = 'postgres') THEN
			CREATE ROLE postgres SUPERUSER LOGIN;
		END IF; END $$`); err != nil {
		t.Logf("could not ensure postgres role: %v", err)
	}

	dbName := "oe_test_" + sanitizeName(pkgName)
	var dbExists bool
	if err := adminDB.Get(&dbExists, `SELECT EXISTS(SELECT 1 FROM pg_database WHERE datname = $1)`, dbName); err != nil {
		t.Logf("check database %s: %v", dbName, err)
	}
	if !dbExists {
		if _, err := adminDB.Exec(fmt.Sprintf(`CREATE DATABASE %s`, dbName)); err != nil {
			t.Fatalf("create database %s: %v", dbName, err)
		}
	}

	dsn := fmt.Sprintf("postgres://%s:%s@%s:%d/%s?sslmode=disable",
		defaultPGUser, defaultPGPass, defaultPGHost, defaultPGPort, dbName)
	db, err := sqlx.Connect("postgres", dsn)
	if err != nil {
		t.Fatalf("connect to test database %s: %v", dbName, err)
	}

	bootstrapKey := dbName
	boot := &schemaBootstrap{}
	actual, loaded := schemaOnce.LoadOrStore(bootstrapKey, boot)
	if loaded {
		boot = actual.(*schemaBootstrap)
	} else {
		// The per-package database persists across `go test` invocations.
		// On a fresh database apply the shipped scripts (the exact schema
		// used by docker-compose); on an already migrated database only
		// apply the idempotent job-control migration.
		var jobsExists bool
		if err := db.Get(&jobsExists, `SELECT EXISTS(SELECT 1 FROM information_schema.tables WHERE table_name = 'jobs')`); err != nil {
			boot.err = err
		} else if !jobsExists {
			boot.err = applyShippedScripts(db)
		} else if err := applyScriptFile(db, "60_job_control.sql"); err != nil {
			boot.err = err
		}
		schemaOnce.Store(bootstrapKey, boot)
	}
	if boot.err != nil {
		t.Fatalf("bootstrap schema for %s: %v", dbName, boot.err)
	}

	data.SetConnectionString(dsn)
	env := &DBEnv{T: t, DB: db, DSN: dsn, Name: dbName}
	env.Reset()
	t.Cleanup(func() { _ = db.Close() })
	return env
}

// Reset wipes all business tables and seeds the minimal fixtures every
// transition test needs. Call at the start of each test.
func (e *DBEnv) Reset() {
	e.T.Helper()
	_, err := e.DB.Exec(`
		TRUNCATE TABLE settings, settings_option, encode, jobs, users, presets
		RESTART IDENTITY CASCADE`)
	if err != nil {
		e.T.Fatalf("truncate tables: %v", err)
	}
	SeedFixtures(e.T, e.DB)
}

// SeedFixtures inserts the shared minimal fixture set: an admin user with a
// known password, the storage/streaming settings the worker reads, and a
// preset used by the real encode stage.
func SeedFixtures(t *testing.T, db *sqlx.DB) {
	t.Helper()
	hash, err := bcrypt.GenerateFromPassword([]byte(TestAdminPassword), bcrypt.DefaultCost)
	if err != nil {
		t.Fatal(err)
	}

	_, err = db.Exec(`
		INSERT INTO users (username, password, role, force_password_reset, active)
		VALUES ('testadmin', $1, 'admin', false, true)
		ON CONFLICT (username) DO UPDATE
		  SET password = EXCLUDED.password, role = 'admin',
		      force_password_reset = false, active = true`, string(hash))
	if err != nil {
		t.Fatalf("seed admin user: %v", err)
	}

	opts := []struct {
		name, title string
		secure      bool
	}{
		{TypesStorageDriver, "Storage Driver", false},
		{TypesS3Streaming, "S3 Streaming", false},
		{TypesSlackWebhook, "Slack Webhook", true},
	}
	for _, o := range opts {
		if _, err := db.Exec(
			`INSERT INTO settings_option (name, description, title, secure)
			 VALUES ($1, $2, $3, $4)`, o.name, o.title, o.title, o.secure); err != nil {
			t.Fatalf("seed setting option %s: %v", o.name, err)
		}
	}
	_, err = db.Exec(`
		INSERT INTO settings (settings_option_id, value, encrypted)
		SELECT id, v.value, false FROM settings_option o
		JOIN (VALUES
			('STORAGE_DRIVER', 's3'),
			('S3_STREAMING', 'disabled'),
			('SLACK_WEBHOOK', '')
		) AS v(name, value) ON v.name = o.name`)
	if err != nil {
		t.Fatalf("seed settings: %v", err)
	}

	_, err = db.Exec(`
		INSERT INTO presets (name, description, data, active, output)
		VALUES ('test_preset', 'test preset',
		        '{"raw":["-hide_banner","-y"]}', true, 'test_output.mp4')
		ON CONFLICT DO NOTHING`)
	if err != nil {
		t.Fatalf("seed preset: %v", err)
	}
}

// CreateJobRow inserts a job (+encode with stale counters) directly and
// returns the job id and guid. status/generation control the starting state.
func CreateJobRow(t *testing.T, db *sqlx.DB, status string, generation int64) (int64, string) {
	t.Helper()
	guid := fmt.Sprintf("testguid-%d-%d", time.Now().UnixNano(), generation)
	var id int64
	err := db.QueryRowx(`
		INSERT INTO jobs (guid, preset, status, source, destination, generation)
		VALUES ($1, 'test_preset', $2, 'input.mp4', 'out/', $3)
		RETURNING id`, guid, status, generation).Scan(&id)
	if err != nil {
		t.Fatalf("insert job: %v", err)
	}
	if _, err := db.Exec(`
		INSERT INTO encode (probe, options, progress, job_id, speed, fps)
		VALUES ('{}', '{}', 42.5, $1, '1.5x', 30)`, id); err != nil {
		t.Fatalf("insert encode: %v", err)
	}
	return id, guid
}

// JobState is a convenience snapshot of the row under test.
type JobState struct {
	Status     string
	Generation int64
	Progress   float64
	Speed      sql.NullString
	FPS        sql.NullFloat64
}

// GetJobState reads the jobs+encode state for assertions.
func GetJobState(t *testing.T, db *sqlx.DB, id int64) JobState {
	t.Helper()
	var st JobState
	err := db.Get(&st, `
		SELECT j.status AS status, j.generation AS generation,
		       e.progress AS progress, e.speed AS speed, e.fps AS fps
		FROM jobs j LEFT JOIN encode e ON e.job_id = j.id
		WHERE j.id = $1`, id)
	if err != nil {
		t.Fatalf("get job state: %v", err)
	}
	return st
}

// RedisEnv is a Redis endpoint plus an optional miniredis handle.
type RedisEnv struct {
	Addr string
	Mini *miniredis.Miniredis
	Real bool
}

// NewRedisEnv returns a Redis protocol endpoint backed by miniredis unless
// OPENENCODER_TEST_REDIS_ADDR points at a real Redis.
func NewRedisEnv(t *testing.T) *RedisEnv {
	t.Helper()
	if addr := os.Getenv("OPENENCODER_TEST_REDIS_ADDR"); addr != "" {
		conn, err := redis.Dial("tcp", addr, redis.DialConnectTimeout(2*time.Second))
		if err != nil {
			t.Skipf("real Redis at %s unreachable: %v", addr, err)
		}
		_, _ = conn.Do("PING")
		conn.Close()
		return &RedisEnv{Addr: addr, Real: true}
	}
	mr, err := miniredis.Run()
	if err != nil {
		t.Fatalf("start miniredis: %v", err)
	}
	t.Cleanup(mr.Close)
	return &RedisEnv{Addr: mr.Addr(), Mini: mr}
}

// NewPool builds a redigo pool for the endpoint.
func (r *RedisEnv) NewPool() *redis.Pool {
	return &redis.Pool{
		MaxActive: 5,
		MaxIdle:   2,
		Wait:      true,
		Dial: func() (redis.Conn, error) {
			return redis.Dial("tcp", r.Addr, redis.DialConnectTimeout(2*time.Second))
		},
	}
}

// NewEnqueuer builds a real gocraft/work enqueuer against the endpoint.
func (r *RedisEnv) NewEnqueuer(namespace string) *work.Enqueuer {
	return work.NewEnqueuer(namespace, r.NewPool())
}

// DeadRedisAddr is a TCP address where nothing listens; enqueue against it
// must fail fast.
const DeadRedisAddr = "127.0.0.1:1"

// ensureLocalPostgres best-effort starts the dedicated test Postgres
// container when the default local endpoint is not listening. Tests that
// set OPENENCODER_TEST_DSN manage their own database; set
// OPENENCODER_TEST_NO_DOCKER=1 to disable this fallback (the DB-backed
// tests then skip when Postgres is absent).
func ensureLocalPostgres(t *testing.T) {
	t.Helper()
	if portOpen(defaultPGHost, defaultPGPort, time.Second) {
		return
	}
	if os.Getenv("OPENENCODER_TEST_DSN") != "" || os.Getenv("OPENENCODER_TEST_NO_DOCKER") == "1" {
		return
	}
	if _, err := exec.LookPath("docker"); err != nil {
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	// Reuse a stopped container with the fixed name.
	_ = exec.CommandContext(ctx, "docker", "start", "oe-test-pg").Run()
	if waitPort(defaultPGHost, defaultPGPort, 20*time.Second) {
		return
	}

	run := exec.CommandContext(ctx, "docker", "run", "-d",
		"--name", "oe-test-pg",
		"-e", "POSTGRES_USER="+defaultPGUser,
		"-e", "POSTGRES_PASSWORD="+defaultPGPass,
		"-e", "POSTGRES_DB=oe_test",
		"-p", fmt.Sprintf("%d:5432", defaultPGPort),
		"postgres:17-alpine")
	if out, err := run.CombinedOutput(); err != nil {
		t.Logf("docker run oe-test-pg failed: %v: %s", err, strings.TrimSpace(string(out)))
		// Name may already exist but be stopped; try starting again.
		_ = exec.CommandContext(ctx, "docker", "start", "oe-test-pg").Run()
	}
	if !waitPort(defaultPGHost, defaultPGPort, 45*time.Second) {
		t.Log("test Postgres did not become ready; DB-backed tests will skip")
	}
}

func portOpen(host string, port int, timeout time.Duration) bool {
	conn, err := net.DialTimeout("tcp", fmt.Sprintf("%s:%d", host, port), timeout)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

func waitPort(host string, port int, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if portOpen(host, port, time.Second) {
			return true
		}
		time.Sleep(500 * time.Millisecond)
	}
	return false
}

// applyShippedScripts executes every scripts/*.sql in lexical order so the
// tests exercise the exact schema shipped with the service.
func applyShippedScripts(db *sqlx.DB) error {
	root := FindRepoRoot()
	entries, err := os.ReadDir(filepath.Join(root, "scripts"))
	if err != nil {
		return err
	}
	var files []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".sql") {
			files = append(files, e.Name())
		}
	}
	sort.Strings(files)
	for _, name := range files {
		if err := ApplyScriptFile(db, name); err != nil {
			return err
		}
	}
	return nil
}

// ApplyScriptFile executes one SQL script from the repo scripts directory.
func ApplyScriptFile(db *sqlx.DB, name string) error {
	content, err := os.ReadFile(filepath.Join(FindRepoRoot(), "scripts", name))
	if err != nil {
		return err
	}
	if _, err := db.Exec(string(content)); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	return nil
}

// applyScriptFile is the package-local wrapper used during bootstrap.
func applyScriptFile(db *sqlx.DB, name string) error { return ApplyScriptFile(db, name) }

// applyEmbeddedSchema creates the schema idempotently for externally
// provided databases. It mirrors scripts/10_schema.sql + 60_job_control.sql.
func applyEmbeddedSchema(db *sqlx.DB) error {
	ddl := []string{
		`CREATE TABLE IF NOT EXISTS jobs (
			id serial NOT NULL,
			guid varchar(128) NOT NULL PRIMARY KEY,
			preset varchar(128) NOT NULL,
			created_date timestamp default CURRENT_TIMESTAMP,
			status varchar(64),
			source varchar(128),
			destination varchar(128),
			generation bigint NOT NULL DEFAULT 1
		)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS jobs_id_uindex ON jobs (id)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS jobs_guid_uindex ON jobs (guid)`,
		`CREATE INDEX IF NOT EXISTS jobs_status_index ON jobs (status)`,
		`CREATE INDEX IF NOT EXISTS jobs_guid_generation_index ON jobs (guid, generation)`,
		`CREATE TABLE IF NOT EXISTS encode (
			id serial NOT NULL PRIMARY KEY,
			probe json,
			progress double precision default 0,
			job_id integer REFERENCES jobs (id),
			speed varchar(64),
			fps double precision default 0,
			options json
		)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS encode_id_uindex ON encode (id)`,
		`CREATE TABLE IF NOT EXISTS users (
			id serial NOT NULL PRIMARY KEY,
			username varchar(128) NOT NULL UNIQUE,
			password varchar(128) NOT NULL,
			role varchar(64),
			force_password_reset boolean default false,
			active boolean default true
		)`,
		`CREATE TABLE IF NOT EXISTS settings_option (
			id serial NOT NULL PRIMARY KEY,
			name varchar(64),
			description varchar(1024),
			title varchar(64),
			secure boolean default false
		)`,
		`CREATE TABLE IF NOT EXISTS settings (
			id serial NOT NULL PRIMARY KEY,
			settings_option_id integer REFERENCES settings_option (id),
			value varchar(256),
			encrypted boolean default false
		)`,
		`CREATE TABLE IF NOT EXISTS presets (
			id serial NOT NULL PRIMARY KEY,
			name varchar(128),
			description varchar,
			data varchar,
			active boolean default false,
			output varchar(128)
		)`,
	}
	for _, q := range ddl {
		if _, err := db.Exec(q); err != nil {
			return err
		}
	}
	return nil
}

// FindRepoRoot locates the repository root by walking up from this source
// file or the test working directory until scripts/10_schema.sql exists.
func FindRepoRoot() string {
	if _, file, _, ok := runtime.Caller(0); ok {
		dir := filepath.Dir(file) // .../api/testsupport
		for i := 0; i < 5; i++ {
			if _, err := os.Stat(filepath.Join(dir, "scripts", "10_schema.sql")); err == nil {
				return dir
			}
			dir = filepath.Dir(dir)
		}
	}
	if cwd, err := os.Getwd(); err == nil {
		dir := cwd
		for i := 0; i < 5; i++ {
			if _, err := os.Stat(filepath.Join(dir, "scripts", "10_schema.sql")); err == nil {
				return dir
			}
			dir = filepath.Dir(dir)
		}
	}
	return "."
}

func sanitizeName(pkg string) string {
	pkg = strings.ReplaceAll(pkg, "/", "_")
	pkg = strings.ReplaceAll(pkg, ".", "_")
	var b strings.Builder
	for _, r := range pkg {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' {
			b.WriteRune(r)
		} else if r >= 'A' && r <= 'Z' {
			b.WriteRune(r + 32)
		} else {
			b.WriteByte('_')
		}
	}
	name := b.String()
	if len(name) > 40 {
		name = name[len(name)-40:]
	}
	return name
}
