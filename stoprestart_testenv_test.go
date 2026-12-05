package gobatch

import (
	"database/sql"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chararch/gobatch/status"
	_ "github.com/mattn/go-sqlite3"
)

const testSchema = `
CREATE TABLE BATCH_JOB_INSTANCE (
 JOB_INSTANCE_ID INTEGER NOT NULL PRIMARY KEY AUTOINCREMENT,
 JOB_NAME VARCHAR(100) NOT NULL,
 JOB_KEY VARCHAR(32) NOT NULL,
 JOB_PARAMS VARCHAR(512) NOT NULL,
 CREATE_TIME DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE TABLE BATCH_JOB_EXECUTION (
 JOB_EXECUTION_ID INTEGER NOT NULL PRIMARY KEY AUTOINCREMENT,
 VERSION BIGINT NOT NULL DEFAULT 0,
 JOB_INSTANCE_ID BIGINT NOT NULL,
 JOB_NAME VARCHAR(100) NOT NULL,
 CREATE_TIME DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
 START_TIME DATETIME NOT NULL DEFAULT '2000-01-01 00:00:00',
 END_TIME DATETIME NOT NULL DEFAULT '2000-01-01 00:00:00',
 STATUS VARCHAR(10) NOT NULL,
 EXIT_CODE VARCHAR(2500) NOT NULL DEFAULT '',
 EXIT_MESSAGE VARCHAR(10000),
 LAST_UPDATED DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE TABLE BATCH_JOB_CONTEXT (
 JOB_CONTEXT_ID INTEGER NOT NULL PRIMARY KEY AUTOINCREMENT,
 JOB_INSTANCE_ID BIGINT NOT NULL,
 JOB_NAME VARCHAR(100) NOT NULL,
 JOB_CONTEXT TEXT,
 CREATE_TIME DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE TABLE BATCH_STEP_EXECUTION (
 STEP_EXECUTION_ID INTEGER NOT NULL PRIMARY KEY AUTOINCREMENT,
 VERSION BIGINT NOT NULL DEFAULT 0,
 JOB_NAME VARCHAR(100) NOT NULL,
 JOB_INSTANCE_ID BIGINT NOT NULL,
 JOB_EXECUTION_ID BIGINT NOT NULL,
 STEP_NAME VARCHAR(100) NOT NULL,
 CREATE_TIME DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
 START_TIME DATETIME NOT NULL DEFAULT '2000-01-01 00:00:00',
 END_TIME DATETIME NOT NULL DEFAULT '2000-01-01 00:00:00',
 STATUS VARCHAR(10) NOT NULL,
 COMMIT_COUNT BIGINT DEFAULT 0,
 READ_COUNT BIGINT DEFAULT 0,
 FILTER_COUNT BIGINT DEFAULT 0,
 WRITE_COUNT BIGINT DEFAULT 0,
 READ_SKIP_COUNT BIGINT DEFAULT 0,
 WRITE_SKIP_COUNT BIGINT DEFAULT 0,
 PROCESS_SKIP_COUNT BIGINT DEFAULT 0,
 ROLLBACK_COUNT BIGINT DEFAULT 0,
 EXECUTION_CONTEXT TEXT NOT NULL,
 STEP_CONTEXT_ID BIGINT NOT NULL,
 EXIT_CODE VARCHAR(2500) NOT NULL DEFAULT '',
 EXIT_MESSAGE VARCHAR(10000),
 LAST_UPDATED DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
);
CREATE TABLE BATCH_STEP_CONTEXT (
 STEP_CONTEXT_ID INTEGER NOT NULL PRIMARY KEY AUTOINCREMENT,
 JOB_INSTANCE_ID BIGINT NOT NULL,
 STEP_NAME VARCHAR(100) NOT NULL,
 STEP_CONTEXT TEXT,
 CREATE_TIME DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
 UNIQUE (JOB_INSTANCE_ID, STEP_NAME)
);
`

// testEnv installs a fresh in-memory sqlite database and resets the process-global
// registries used by the framework.
type testEnv struct {
	t  *testing.T
	db *sql.DB
}

func setupTestEnv(t *testing.T) *testEnv {
	t.Helper()
	//wait for any execution started by a previous test to finish before swapping
	//the process-global database out from under it
	if db != nil {
		waitFor(t, 10*time.Second, "previous test executions to settle", func() bool {
			return runningInstances.count() == 0
		})
	}
	//a single connection avoids separate :memory: databases per pooled connection
	dsn := "file:" + strings.ReplaceAll(t.Name(), "/", "_") + "?mode=memory&cache=shared&_busy_timeout=5000&_txlock=immediate"
	database, err := sql.Open("sqlite3", dsn)
	if err != nil {
		t.Fatalf("open sqlite db: %v", err)
	}
	//chunk steps hold a transaction open while the framework writes its bookkeeping
	//on other connections, so the pool must be able to hand out more than one.
	database.SetMaxOpenConns(8)
	database.SetMaxIdleConns(8)
	if _, err := database.Exec(testSchema); err != nil {
		t.Fatalf("create schema: %v", err)
	}
	txManager = nil
	SetDB(database)
	jobRegistry = make(map[string]Job)
	runningInstances = &instanceTracker{m: make(map[int64]int)}
	instanceLocks = sync.Map{}
	return &testEnv{t: t, db: database}
}

func (e *testEnv) close() {
	//let every execution started by this test finish before closing the database, so
	//an in-flight job cannot write into a later test's database
	if runningInstances.count() > 0 {
		waitFor(e.t, 10*time.Second, "test executions to settle", func() bool { return runningInstances.count() == 0 })
	}
	e.db.Close()
}

func (e *testEnv) exec(query string, args ...interface{}) sql.Result {
	e.t.Helper()
	res, err := e.db.Exec(query, args...)
	if err != nil {
		e.t.Fatalf("exec %q: %v", query, err)
	}
	return res
}

func (e *testEnv) jobStatus(executionId int64) status.BatchStatus {
	e.t.Helper()
	var s string
	if err := e.db.QueryRow("SELECT STATUS FROM BATCH_JOB_EXECUTION WHERE JOB_EXECUTION_ID=?", executionId).Scan(&s); err != nil {
		e.t.Fatalf("query job status: %v", err)
	}
	return status.BatchStatus(s)
}

func (e *testEnv) stepRows(jobInstanceId int64, stepName string) []stepRow {
	e.t.Helper()
	rows, err := e.db.Query("SELECT STEP_EXECUTION_ID, STATUS, READ_COUNT, WRITE_COUNT, COMMIT_COUNT, ROLLBACK_COUNT, STEP_CONTEXT_ID, EXECUTION_CONTEXT FROM BATCH_STEP_EXECUTION WHERE JOB_INSTANCE_ID=? AND STEP_NAME=? ORDER BY STEP_EXECUTION_ID", jobInstanceId, stepName)
	if err != nil {
		e.t.Fatalf("query step rows: %v", err)
	}
	defer rows.Close()
	var result []stepRow
	for rows.Next() {
		var r stepRow
		if err := rows.Scan(&r.id, &r.status, &r.read, &r.write, &r.commit, &r.rollback, &r.stepContextId, &r.execCtx); err != nil {
			e.t.Fatalf("scan step row: %v", err)
		}
		result = append(result, r)
	}
	return result
}

type stepRow struct {
	id            int64
	status        string
	read          int64
	write         int64
	commit        int64
	rollback      int64
	stepContextId int64
	execCtx       string
}

func (e *testEnv) countNonTerminalExecutions(jobInstanceId int64) int {
	e.t.Helper()
	var n int
	if err := e.db.QueryRow("SELECT COUNT(*) FROM BATCH_JOB_EXECUTION WHERE JOB_INSTANCE_ID=? AND STATUS IN ('STARTING','STARTED','STOPPING')", jobInstanceId).Scan(&n); err != nil {
		e.t.Fatalf("count non-terminal: %v", err)
	}
	return n
}

func (e *testEnv) lastJobExecution(jobInstanceId int64) (int64, status.BatchStatus) {
	e.t.Helper()
	var id int64
	var s string
	if err := e.db.QueryRow("SELECT JOB_EXECUTION_ID, STATUS FROM BATCH_JOB_EXECUTION WHERE JOB_INSTANCE_ID=? ORDER BY JOB_EXECUTION_ID DESC LIMIT 1", jobInstanceId).Scan(&id, &s); err != nil {
		e.t.Fatalf("query last job execution: %v", err)
	}
	return id, status.BatchStatus(s)
}

func waitFor(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}
