package store

import (
	"context"
	"database/sql/driver"
	"errors"
	"io"
	"reflect"
	"sync/atomic"

	"modernc.org/sqlite"
)

// The token and service caches (authcache.go) must never serve a row a
// write has changed. Rather than trust every write path to invalidate them
// (there are hundreds, and new ones get added), SQLite itself reports what
// the writer changes: every write goes through the one writer connection,
// and its pre-update hook sees each row inserted, updated or deleted, by any
// statement, trigger or foreign key cascade, in any table. A transaction
// that touched a watched table marks it dirty when it commits (the commit
// hook), and once the statement or COMMIT that committed it returns, the
// table's generation moves on. A cached entry carries the generation it was
// read under, taken before the read, and is served only while that is still
// the current one.
//
// The generation moves after the commit, so a read that started before the
// commit can only be stamped with an older generation; and it moves before
// the write returns to its caller, so a request that starts after a revoke,
// a pause or a disable has returned reads the database again.

// Watched groups of tables, one generation each.
const (
	watchApps     = iota // apps, their tokens and the users who made them
	watchServices        // services and the peer links they name
	watchCount
)

// watchedTables maps a table to the bit of its group.
var watchedTables = map[string]uint32{
	"apps":       1 << watchApps,
	"app_tokens": 1 << watchApps,
	"users":      1 << watchApps,
	"services":   1 << watchServices,
	"peer_links": 1 << watchServices,
}

type changeWatch struct {
	// touched are the groups the writer's open transaction changed; the
	// hooks run on the writer, one statement at a time.
	touched atomic.Uint32
	// dirty are the groups of transactions that have reached their commit
	// and whose generation has not moved yet.
	dirty atomic.Uint32
	gens  [watchCount]atomic.Uint64
}

// gen is the current generation of a group.
func (w *changeWatch) gen(group int) uint64 { return w.gens[group].Load() }

func (w *changeWatch) preUpdate(d sqlite.SQLitePreUpdateData) {
	if bit := watchedTables[d.TableName]; bit != 0 && d.DatabaseName == "main" {
		w.touched.Or(bit)
	}
}

// commit runs before SQLite commits a transaction (or a statement outside
// one); returning 0 lets the commit go ahead.
func (w *changeWatch) commit() int32 {
	if t := w.touched.Swap(0); t != 0 {
		w.dirty.Or(t)
	}
	return 0
}

func (w *changeWatch) rollback() { w.touched.Store(0) }

// settle moves on the generation of every group a finished commit changed.
// It runs after each call on the writer that can end a commit.
func (w *changeWatch) settle() {
	if w.dirty.Load() == 0 {
		return
	}
	d := w.dirty.Swap(0)
	for g := range watchCount {
		if d&(1<<g) != 0 {
			w.gens[g].Add(1)
		}
	}
}

// hooker is what the writer's driver connection offers to register hooks.
type hooker interface {
	RegisterPreUpdateHook(sqlite.PreUpdateHookFn)
	RegisterCommitHook(sqlite.CommitHookFn)
	RegisterRollbackHook(sqlite.RollbackHookFn)
}

// watchConnector opens the writer's connections with the hooks on, wrapped
// so that every call that can end a commit settles the generations.
type watchConnector struct {
	base driver.Connector
	w    *changeWatch
}

func (c watchConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.base.Connect(ctx)
	if err != nil {
		return nil, err
	}
	h, ok := conn.(hooker)
	if !ok {
		_ = conn.Close()
		return nil, errors.New("sqlite connection has no hooks")
	}
	h.RegisterPreUpdateHook(c.w.preUpdate)
	h.RegisterCommitHook(c.w.commit)
	h.RegisterRollbackHook(c.w.rollback)
	return &watchConn{conn: conn, w: c.w}, nil
}

func (c watchConnector) Driver() driver.Driver { return c.base.Driver() }

// The interfaces the sqlite driver's connection, statement and rows
// implement, which the wrappers pass on.
type (
	sqliteConn interface {
		driver.Conn
		driver.ConnBeginTx
		driver.ConnPrepareContext
		driver.ExecerContext
		driver.QueryerContext
		driver.Pinger
		driver.SessionResetter
		driver.Validator
	}
	sqliteStmt interface {
		driver.Stmt
		driver.StmtExecContext
		driver.StmtQueryContext
	}
)

type watchConn struct {
	conn driver.Conn
	w    *changeWatch
}

func (c *watchConn) full() (sqliteConn, error) {
	if fc, ok := c.conn.(sqliteConn); ok {
		return fc, nil
	}
	return nil, errors.New("sqlite connection lacks a context method")
}

func (c *watchConn) Prepare(query string) (driver.Stmt, error) {
	return c.PrepareContext(context.Background(), query)
}

func (c *watchConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	fc, err := c.full()
	if err != nil {
		return nil, err
	}
	st, err := fc.PrepareContext(ctx, query)
	if err != nil {
		return nil, err
	}
	return &watchStmt{st: st, w: c.w}, nil
}

func (c *watchConn) Close() error { return c.conn.Close() }

func (c *watchConn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}

func (c *watchConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	fc, err := c.full()
	if err != nil {
		return nil, err
	}
	tx, err := fc.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	return &watchTx{tx: tx, w: c.w}, nil
}

func (c *watchConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	fc, err := c.full()
	if err != nil {
		return nil, err
	}
	defer c.w.settle()
	return fc.ExecContext(ctx, query, args)
}

func (c *watchConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	fc, err := c.full()
	if err != nil {
		return nil, err
	}
	rows, err := fc.QueryContext(ctx, query, args)
	c.w.settle()
	if err != nil {
		return nil, err
	}
	return wrapRows(rows, c.w), nil
}

func (c *watchConn) Ping(ctx context.Context) error {
	fc, err := c.full()
	if err != nil {
		return err
	}
	return fc.Ping(ctx)
}

func (c *watchConn) ResetSession(ctx context.Context) error {
	fc, err := c.full()
	if err != nil {
		return err
	}
	return fc.ResetSession(ctx)
}

func (c *watchConn) IsValid() bool {
	fc, err := c.full()
	return err == nil && fc.IsValid()
}

type watchTx struct {
	tx driver.Tx
	w  *changeWatch
}

func (t *watchTx) Commit() error {
	defer t.w.settle()
	return t.tx.Commit()
}

func (t *watchTx) Rollback() error {
	defer t.w.settle()
	return t.tx.Rollback()
}

type watchStmt struct {
	st driver.Stmt
	w  *changeWatch
}

func (s *watchStmt) Close() error  { return s.st.Close() }
func (s *watchStmt) NumInput() int { return s.st.NumInput() }

func (s *watchStmt) Exec(args []driver.Value) (driver.Result, error) {
	return s.ExecContext(context.Background(), named(args))
}

func (s *watchStmt) Query(args []driver.Value) (driver.Rows, error) {
	return s.QueryContext(context.Background(), named(args))
}

func (s *watchStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	fs, ok := s.st.(sqliteStmt)
	if !ok {
		return nil, errors.New("sqlite statement lacks a context method")
	}
	defer s.w.settle()
	return fs.ExecContext(ctx, args)
}

func (s *watchStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	fs, ok := s.st.(sqliteStmt)
	if !ok {
		return nil, errors.New("sqlite statement lacks a context method")
	}
	rows, err := fs.QueryContext(ctx, args)
	s.w.settle()
	if err != nil {
		return nil, err
	}
	return wrapRows(rows, s.w), nil
}

func named(args []driver.Value) []driver.NamedValue {
	out := make([]driver.NamedValue, len(args))
	for i, v := range args {
		out[i] = driver.NamedValue{Ordinal: i + 1, Value: v}
	}
	return out
}

// watchRows settles after the last row and on Close: a statement outside a
// transaction that writes and returns rows (RETURNING) commits when it
// finishes.
type watchRows struct {
	driver.Rows
	w *changeWatch
}

// typedRows also passes on the column type methods the sqlite driver's
// rows have, so sql.Rows.ColumnTypes reads the same through the wrapper.
type typedRows struct {
	*watchRows
	types columnTyper
}

type columnTyper interface {
	driver.RowsColumnTypeDatabaseTypeName
	driver.RowsColumnTypeLength
	driver.RowsColumnTypeNullable
	driver.RowsColumnTypePrecisionScale
	driver.RowsColumnTypeScanType
}

func wrapRows(r driver.Rows, w *changeWatch) driver.Rows {
	wr := &watchRows{Rows: r, w: w}
	if ct, ok := r.(columnTyper); ok {
		return typedRows{wr, ct}
	}
	return wr
}

func (r *watchRows) Next(dest []driver.Value) error {
	err := r.Rows.Next(dest)
	if err == io.EOF {
		r.w.settle()
	}
	return err
}

func (r *watchRows) Close() error {
	defer r.w.settle()
	return r.Rows.Close()
}

func (r typedRows) ColumnTypeDatabaseTypeName(i int) string {
	return r.types.ColumnTypeDatabaseTypeName(i)
}
func (r typedRows) ColumnTypeLength(i int) (int64, bool)  { return r.types.ColumnTypeLength(i) }
func (r typedRows) ColumnTypeNullable(i int) (bool, bool) { return r.types.ColumnTypeNullable(i) }
func (r typedRows) ColumnTypePrecisionScale(i int) (int64, int64, bool) {
	return r.types.ColumnTypePrecisionScale(i)
}
func (r typedRows) ColumnTypeScanType(i int) reflect.Type { return r.types.ColumnTypeScanType(i) }
