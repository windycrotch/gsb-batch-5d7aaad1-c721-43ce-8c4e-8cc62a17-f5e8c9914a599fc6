package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// fakeEngine stands for one Stoolap engine: its connections share its
// poison, as the connections of one engine share its WAL.
type fakeEngine struct {
	mu       sync.Mutex
	poisoned bool
	live     int
	closed   bool
	writes   int
}

type fakeConnector struct{ e *fakeEngine }

func (c *fakeConnector) Connect(context.Context) (driver.Conn, error) {
	c.e.mu.Lock()
	defer c.e.mu.Unlock()
	if c.e.closed {
		return nil, errors.New("connector is closed")
	}
	c.e.live++
	return &fakeConn{e: c.e}, nil
}

func (c *fakeConnector) Driver() driver.Driver { return nil }

func (c *fakeConnector) Close() error {
	c.e.mu.Lock()
	defer c.e.mu.Unlock()
	if c.e.live > 0 {
		return fmt.Errorf("closed with %d connections open: the engine would stay", c.e.live)
	}
	c.e.closed = true
	return nil
}

type fakeConn struct{ e *fakeEngine }

func (c *fakeConn) ExecContext(_ context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
	c.e.mu.Lock()
	defer c.e.mu.Unlock()
	switch {
	case c.e.poisoned:
		return nil, errors.New("internal error: WAL is poisoned after a write failure; reopen the database")
	case query == "FAIL":
		c.e.poisoned = true
		return nil, errors.New("internal error: failed to sync WAL file: input/output error")
	}
	c.e.writes++
	return driver.RowsAffected(1), nil
}

func (c *fakeConn) QueryContext(context.Context, string, []driver.NamedValue) (driver.Rows, error) {
	return nil, errors.New("not used")
}
func (c *fakeConn) PrepareContext(context.Context, string) (driver.Stmt, error) {
	return nil, errors.New("not used")
}
func (c *fakeConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	return nil, errors.New("not used")
}
func (c *fakeConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("not used") }
func (c *fakeConn) Begin() (driver.Tx, error)           { return nil, errors.New("not used") }
func (c *fakeConn) Ping(context.Context) error          { return nil }
func (c *fakeConn) ResetSession(context.Context) error  { return nil }
func (c *fakeConn) IsValid() bool                       { return true }
func (c *fakeConn) Close() error {
	c.e.mu.Lock()
	c.e.live--
	c.e.mu.Unlock()
	return nil
}

func TestPoisonedWALOpensTheDatabaseAgain(t *testing.T) {
	var engines []*fakeEngine
	open := func(string) (driver.Connector, error) {
		e := &fakeEngine{}
		engines = append(engines, e)
		return &fakeConnector{e: e}, nil
	}
	var logged []string
	logf := func(format string, args ...any) { logged = append(logged, fmt.Sprintf(format, args...)) }
	r, err := newReopener("file:///x", logf, open)
	if err != nil {
		t.Fatal(err)
	}
	db := sql.OpenDB(r)
	db.SetMaxOpenConns(1)
	defer db.Close()

	if _, err := db.Exec("INSERT 1"); err != nil {
		t.Fatal(err)
	}
	// The failure that poisons the WAL comes back as it is: its outcome is
	// Stoolap's to tell, and a second run could write twice.
	if _, err := db.Exec("FAIL"); err == nil || !strings.Contains(err.Error(), "failed to sync WAL") {
		t.Fatalf("the failing write: got %v", err)
	}
	// The next write gets the poison, which wrote nothing: it runs again on
	// the engine opened again, and the caller sees no error.
	if _, err := db.Exec("INSERT 2"); err != nil {
		t.Fatalf("a write after the poison: %v", err)
	}
	if len(engines) != 2 {
		t.Fatalf("engines opened: %d, want 2", len(engines))
	}
	if !engines[0].closed || engines[0].live != 0 {
		t.Fatalf("the poisoned engine: closed %v, live %d", engines[0].closed, engines[0].live)
	}
	if engines[0].writes != 1 || engines[1].writes != 1 {
		t.Fatalf("writes: %d then %d, want 1 and 1", engines[0].writes, engines[1].writes)
	}
	all := strings.Join(logged, "\n")
	for _, want := range []string{"failed to sync WAL file", "open again"} {
		if !strings.Contains(all, want) {
			t.Errorf("the log has no %q:\n%s", want, all)
		}
	}
}

// The real engine, end to end: Open, a write, Close and Open again.
func TestOpenWritesAndCloses(t *testing.T) {
	path := filepath.Join(t.TempDir(), "node.db")
	for i := 0; i < 2; i++ {
		db, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := Set(db, "k", []byte(fmt.Sprint(i))); err != nil {
			t.Fatal(err)
		}
		v, ok, err := Get(db, "k")
		if err != nil || !ok || string(v) != fmt.Sprint(i) {
			t.Fatalf("Get: %q %v %v", v, ok, err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
	}
}
