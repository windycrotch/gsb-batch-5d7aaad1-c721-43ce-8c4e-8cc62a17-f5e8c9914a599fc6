package store

import (
	"context"
	"database/sql/driver"
	"errors"
	"io"
	"strings"
	"sync"

	stoolap "github.com/stoolap/stoolap-go"
)

// poisonText is in the error Stoolap gives every write after one write or
// sync of its WAL failed. The engine refuses all writes from then on, until
// it is closed and opened again.
const poisonText = "WAL is poisoned"

func isPoisoned(err error) bool {
	return err != nil && strings.Contains(err.Error(), poisonText)
}

// isWALError is an error of the WAL itself: the failure that poisons it, or
// the poison. It goes to the log, because the node shows no other trace of
// it, and the first one tells why the WAL stopped.
func isWALError(err error) bool {
	return err != nil && strings.Contains(err.Error(), "WAL")
}

// reopener is the connector of a node's database. It gives the connections
// of one Stoolap engine and, after the engine's WAL is poisoned, closes that
// engine and opens it again: without this, the node refuses every write
// until the process starts again.
//
// Stoolap keeps one engine for each DSN and closes it only when the last
// handle to it closes. So the reopen waits until no connection of the old
// engine is open; with one open connection (store.Open), database/sql
// closes the bad connection before it asks for a new one.
type reopener struct {
	dsn  string
	logf func(format string, args ...any)
	open func(dsn string) (driver.Connector, error)

	mu       sync.Mutex
	idle     *sync.Cond // signalled when live goes down
	base     driver.Connector
	live     int  // open connections of base
	poisoned bool // base's WAL is poisoned: open it again before the next connection
	closed   bool
}

func openStoolap(dsn string) (driver.Connector, error) {
	return (&stoolap.Driver{}).OpenConnector(dsn)
}

func newReopener(dsn string, logf func(string, ...any), open func(string) (driver.Connector, error)) (*reopener, error) {
	base, err := open(dsn)
	if err != nil {
		return nil, err
	}
	r := &reopener{dsn: dsn, logf: logf, open: open, base: base}
	r.idle = sync.NewCond(&r.mu)
	return r, nil
}

func (r *reopener) log(format string, args ...any) {
	if r.logf != nil {
		r.logf(format, args...)
	}
}

// database/sql closes the connector in DB.Close only when it is an io.Closer.
var _ io.Closer = (*reopener)(nil)

func (r *reopener) Driver() driver.Driver { return &stoolap.Driver{} }

func (r *reopener) Connect(ctx context.Context) (driver.Conn, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil, errors.New("store: the database is closed")
	}
	if r.poisoned {
		if err := r.reopenLocked(ctx); err != nil {
			return nil, err
		}
	}
	c, err := r.base.Connect(ctx)
	if err != nil {
		return nil, err
	}
	r.live++
	return &conn{Conn: c, r: r}, nil
}

// reopenLocked closes the poisoned engine and opens it again. It waits for
// the connections of the old engine to close, or for ctx to end.
func (r *reopener) reopenLocked(ctx context.Context) error {
	if r.live > 0 {
		stop := context.AfterFunc(ctx, func() {
			r.mu.Lock()
			r.idle.Broadcast()
			r.mu.Unlock()
		})
		defer stop()
		for r.live > 0 && ctx.Err() == nil && !r.closed {
			r.idle.Wait()
		}
		if r.closed {
			return errors.New("store: the database is closed")
		}
		if r.live > 0 {
			return ctx.Err()
		}
	}
	if err := r.base.(interface{ Close() error }).Close(); err != nil {
		r.log("store: cannot close the database after its WAL failed: %v", err)
	}
	base, err := r.open(r.dsn)
	if err != nil {
		// base is closed now: every Connect tries to open it again.
		r.log("store: cannot open the database again after its WAL failed: %v", err)
		return err
	}
	r.base = base
	r.poisoned = false
	r.log("store: the database is open again after its WAL failed")
	return nil
}

// failed looks at an error of a connection. A WAL error goes to the log; a
// poisoned WAL marks the engine to open again.
func (r *reopener) failed(err error) {
	if !isWALError(err) {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.poisoned { // logged once for each engine
		return
	}
	r.log("store: %v", err)
	if isPoisoned(err) {
		r.poisoned = true
	}
}

func (r *reopener) closeConn() {
	r.mu.Lock()
	r.live--
	r.idle.Broadcast()
	r.mu.Unlock()
}

// Close closes the engine. database/sql calls it from DB.Close, after the
// connections.
func (r *reopener) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil
	}
	r.closed = true
	r.idle.Broadcast()
	return r.base.(interface{ Close() error }).Close()
}

// conn is a connection of the reopener. After a poisoned WAL it is no longer
// valid, so database/sql closes it; a statement that got the poison gets
// driver.ErrBadConn, and database/sql runs it again on a new connection, of
// the engine opened again. The poison refuses a write before it changes
// anything, so the second run does not do the write twice.
//
// imece uses no transactions and no prepared statements, so these pass
// through without a check.
type conn struct {
	driver.Conn
	r    *reopener
	bad  bool
	once sync.Once
}

func (c *conn) check(err error) error {
	if err == nil {
		return nil
	}
	c.r.failed(err)
	if isPoisoned(err) {
		c.bad = true
		return driver.ErrBadConn
	}
	return err
}

func (c *conn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if c.bad {
		return nil, driver.ErrBadConn
	}
	res, err := c.Conn.(driver.ExecerContext).ExecContext(ctx, query, args)
	return res, c.check(err)
}

func (c *conn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if c.bad {
		return nil, driver.ErrBadConn
	}
	rows, err := c.Conn.(driver.QueryerContext).QueryContext(ctx, query, args)
	return rows, c.check(err)
}

func (c *conn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	return c.Conn.(driver.ConnPrepareContext).PrepareContext(ctx, query)
}

func (c *conn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	return c.Conn.(driver.ConnBeginTx).BeginTx(ctx, opts)
}

func (c *conn) Ping(ctx context.Context) error {
	return c.check(c.Conn.(driver.Pinger).Ping(ctx))
}

func (c *conn) ResetSession(ctx context.Context) error {
	if c.bad {
		return driver.ErrBadConn
	}
	return c.Conn.(driver.SessionResetter).ResetSession(ctx)
}

func (c *conn) IsValid() bool {
	return !c.bad && c.Conn.(driver.Validator).IsValid()
}

func (c *conn) Close() error {
	err := c.Conn.Close()
	c.once.Do(c.r.closeConn)
	return err
}
