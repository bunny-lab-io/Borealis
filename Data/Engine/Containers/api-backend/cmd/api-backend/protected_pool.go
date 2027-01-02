package main

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"strings"
	"time"
)

// The private application and ownership pools share this boundary. Do not
// classify SELECT as read-only (functions and writable CTEs can have effects).
// The inner connection remains pinned through row consumption and commit.
// Only the bootstrap/lease/settlement protocol can use its own narrow store.
type protectedConnector struct {
	setup  pendingSetupProof
	pool   *sql.DB
	writer expansionWriter
	own    bool
}

func (c protectedConnector) Driver() driver.Driver {
	if c.setup != nil {
		return protectedDriver{}
	}
	return protectedDriver{enqueue: c.enqueuePair, update: c.enqueueUpdate, runtime: c.writer.runtime}
}

type protectedDriver struct {
	update  func(context.Context, string, clusterMutation) (map[string]any, error)
	enqueue protectedQueueFunc
	runtime *expansionRuntime
}

func (protectedDriver) Open(string) (driver.Conn, error) { return nil, errExpansionHeld }
func (c protectedConnector) Close() error {
	if c.own {
		return c.pool.Close()
	}
	return nil
}
func (c protectedConnector) Connect(ctx context.Context) (driver.Conn, error) {
	if c.pool == nil || (c.writer.runtime == nil) == (c.setup == nil) {
		return nil, errExpansionHeld
	}
	inner, err := c.pool.Conn(ctx)
	if err != nil {
		return nil, err
	}
	if c.own && !initialRWMatches(ctx, inner, c.writer.origin.System) {
		_ = inner.Close()
		return nil, errExpansionHeld
	}
	return &protectedConn{inner: inner, writer: c.writer, setup: c.setup}, nil
}

type protectedConn struct {
	setup   pendingSetupProof
	inner   *sql.Conn
	writer  expansionWriter
	current *protectedTx
}
type protectedTx struct {
	pending  *protectedLaunchProof
	conn     *protectedConn
	tx       *sql.Tx
	ctx      context.Context
	cancel   context.CancelFunc
	grant    expansionGrant
	opts     sql.TxOptions
	implicit bool
}

func (c *protectedConn) Close() error {
	if c.current != nil {
		_ = c.current.Rollback()
	}
	return c.inner.Close()
}

// Ping must contact the pinned backend even while the controller is
// passive. It proves connectivity only. The startup handler separately
// requires the sealed claim and never treats Ping as a grant.
func (c *protectedConn) Ping(ctx context.Context) error {
	if c.current != nil {
		return errExpansionHeld
	}
	err := c.inner.PingContext(ctx)
	if errors.Is(err, sql.ErrConnDone) {
		return driver.ErrBadConn
	}
	return err
}
func (c *protectedConn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}
func (c *protectedConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	options := sql.TxOptions{Isolation: sql.IsolationLevel(opts.Isolation), ReadOnly: opts.ReadOnly}
	if options.Isolation == sql.LevelDefault {
		options.Isolation = sql.LevelReadCommitted
	}
	if c.current != nil || (options.Isolation != sql.LevelReadCommitted && options.Isolation != sql.LevelRepeatableRead && options.Isolation != sql.LevelSerializable) {
		return nil, errExpansionHeld
	}
	var grant expansionGrant
	var pending *protectedLaunchProof
	var err error
	if c.setup != nil {
		p, e := c.setup(ctx)
		if e != nil || !p.pendingValid() || p.Origin != c.writer.origin || options.ReadOnly {
			return nil, errBootstrapPassive
		}
		pending = &p
		if p.Resume {
			options.ReadOnly = true
		}
	} else {
		grant, err = c.writer.observedGrant(settlementOnly(ctx))
		if admitted, ok := ctx.Value(protectedRequestGrantKey{}).(expansionGrant); ok && !grant.coversGrant(admitted, time.Now()) {
			return nil, errExpansionHeld
		}
	}

	if err != nil {
		return nil, err
	}
	life, cancel := context.WithTimeout(ctx, clusterControllerLeaseAcquireTimeout)
	tx, err := c.inner.BeginTx(life, &options)
	if err != nil {
		cancel()
		// Only this pre-statement boundary can trigger automatic replacement.
		if errors.Is(err, sql.ErrConnDone) {
			return nil, driver.ErrBadConn
		}
		return nil, err
	}
	t := &protectedTx{conn: c, tx: tx, ctx: life, cancel: cancel, grant: grant, opts: options, pending: pending}
	var ok bool
	if err = tx.QueryRowContext(life, expansionShared, c.writer.origin.Installation).Scan(&ok); err == nil && ok {
		err = t.check()
	}
	if err != nil || !ok {
		_ = t.Rollback()
		return nil, errors.Join(errExpansionHeld, err)
	}
	c.current = t
	return t, nil
}
func (t *protectedTx) release()        { t.conn.current = nil; t.cancel() }
func (t *protectedTx) Rollback() error { defer t.release(); return t.tx.Rollback() }
func (t *protectedTx) check() error {
	if t.pending != nil {
		return t.pending.checkPending(t.ctx, t.tx)
	}
	return t.conn.writer.runtimeCheckOptions(t.ctx, t.tx, t.grant, t.opts)
}

func (t *protectedTx) Commit() error {
	defer t.release()
	if err := t.check(); err != nil {
		_ = t.tx.Rollback()
		return errors.Join(errExpansionHeld, err)
	}
	// database/sql retries driver.ErrBadConn even when nested in a joined
	// error. Never expose it as retryable after sending a commit.
	if err := commitExpansion(t.tx); err != nil {
		return errExpansionCommit
	}
	return nil
}

// Repository stores pass fixed statements with bound parameters. Transaction
// control, scripts and DDL have separate owners. Never pass them through an
// implicit application transaction. Unsupported statements fail closed.
func protectedStatement(q string) bool {
	q = strings.TrimSuffix(strings.TrimSpace(q), ";")
	if q == schedulerRoutePublicationLock {
		return true
	}
	if strings.Contains(q, ";") {
		return false
	}
	verb, _, _ := strings.Cut(strings.ToUpper(q), " ")
	if i := strings.IndexAny(verb, "\n\r\t"); i >= 0 {
		verb = verb[:i]
	}
	switch verb {
	case "SELECT", "WITH", "INSERT", "UPDATE", "DELETE", "VALUES":
		return true
	}
	return false
}

func (c *protectedConn) start(ctx context.Context, q string, args []driver.NamedValue) ([]any, bool, error) {
	if !protectedStatement(q) {
		return nil, false, errExpansionHeld
	}
	values := make([]any, len(args))
	for i, arg := range args {
		if arg.Name != "" {
			return nil, false, errExpansionHeld
		}
		values[i] = arg.Value
	}
	implicit := c.current == nil
	if implicit {
		if _, err := c.BeginTx(ctx, driver.TxOptions{}); err != nil {
			return nil, false, err
		}
		c.current.implicit = true
	} else if c.current.implicit {
		// A pinned connection can be called again before its implicit Rows.Close.
		// Never admit a second operation into the first caller's transaction.
		return nil, false, errExpansionHeld
	} else if err := c.current.ctx.Err(); err != nil {
		return nil, false, err
	}
	return values, implicit, nil
}

// BeginTx cancellation alone may wait for a running driver call. Bound the
// statement itself by both the caller and transaction, including row reads.
func (t *protectedTx) statement(ctx context.Context) (context.Context, context.CancelFunc) {
	deadline, _ := t.ctx.Deadline() // BeginTx always sets a bounded lifetime
	call, cancel := context.WithDeadline(ctx, deadline)
	stop := context.AfterFunc(t.ctx, cancel)
	if t.ctx.Err() != nil {
		cancel()
	}
	return call, func() { stop(); cancel() }
}

func (c *protectedConn) ExecContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	values, implicit, err := c.start(ctx, q, args)
	if err != nil {
		return nil, err
	}
	call, release := c.current.statement(ctx)
	result, err := c.current.tx.ExecContext(call, q, values...)
	release()
	if implicit {
		if err != nil {
			_ = c.current.Rollback()
		} else if err = c.current.Commit(); err != nil {
			return nil, err
		}
	}
	return result, err
}
func (c *protectedConn) QueryContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	values, implicit, err := c.start(ctx, q, args)
	if err != nil {
		return nil, err
	}
	call, release := c.current.statement(ctx)
	rows, err := c.current.tx.QueryContext(call, q, values...)
	if err != nil {
		release()
		if implicit {
			_ = c.current.Rollback()
		}
		return nil, err
	}
	names, err := rows.Columns()
	if err != nil {
		_ = rows.Close()
		release()
		if implicit {
			_ = c.current.Rollback()
		}
		return nil, err
	}
	r := &protectedRows{rows: rows, names: names, release: release}
	if implicit {
		r.tx = c.current
	}
	return r, nil
}

type protectedRows struct {
	rows    *sql.Rows
	names   []string
	tx      *protectedTx
	release context.CancelFunc
}

func (r *protectedRows) Columns() []string { return r.names }
func (r *protectedRows) finish(err error) error {
	if closeErr := r.rows.Close(); err == nil {
		err = closeErr
	}
	if r.release != nil {
		r.release()
		r.release = nil
	}
	if r.tx != nil {
		t := r.tx
		r.tx = nil
		if err != nil {
			_ = t.Rollback()
		} else {
			err = t.Commit()
		}
	}
	return err
}
func (r *protectedRows) Close() error { return r.finish(r.rows.Err()) }
func (r *protectedRows) Next(dst []driver.Value) error {
	if !r.rows.Next() {
		if err := r.finish(r.rows.Err()); err != nil {
			return err
		}
		return io.EOF
	}
	fields := make([]any, len(dst))
	for i := range fields {
		// database/sql handles NULL and copies transient bytes for *any.
		// *driver.Value is a distinct type and rejects SQL NULL.
		fields[i] = (*any)(&dst[i])
	}
	if err := r.rows.Scan(fields...); err != nil {
		return r.finish(err)
	}
	return nil
}

// Prepare never exposes an unguarded backend statement. Revalidate on every
// use, including a cached statement used after a reconnect or grant change.
func (c *protectedConn) Prepare(q string) (driver.Stmt, error) {
	if !protectedStatement(q) {
		return nil, errExpansionHeld
	}
	return protectedStmt{c, q}, nil
}

type protectedStmt struct {
	c *protectedConn
	q string
}

func (protectedStmt) NumInput() int                              { return -1 }
func (protectedStmt) Close() error                               { return nil }
func (protectedStmt) Exec([]driver.Value) (driver.Result, error) { return nil, errExpansionHeld }
func (protectedStmt) Query([]driver.Value) (driver.Rows, error)  { return nil, errExpansionHeld }
func (s protectedStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	return s.c.ExecContext(ctx, s.q, args)
}
func (s protectedStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	return s.c.QueryContext(ctx, s.q, args)
}
