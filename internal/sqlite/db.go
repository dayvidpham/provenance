// Package sqlite provides the SQLite persistence layer for the Provenance task
// dependency tracker.
//
// A DB owns a database/sql pool backed by modernc.org/sqlite. Operations that
// need connection-local state (TEMP tables, PRAGMAs, or an explicit SQLite write
// transaction) hold a connScope, which pins one *sql.Conn until it is released.
package sqlite

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dayvidpham/provenance/pkg/ptypes"
	moderncsqlite "modernc.org/sqlite"
)

// runtimePoolSize is the bounded file-backed database/sql pool size. SQLite
// permits many readers but only one writer; four connections cover the normal
// Apply-plus-reader workload without creating an unbounded connection fan-out.
const runtimePoolSize = 4

// memoryPoolSize keeps every :memory: open serialized. A unique shared-cache
// URI allows activation and later scopes to see the same database while this
// one pooled connection keeps the memory database alive.
const memoryPoolSize = 1

const (
	sqliteDriverName = "sqlite"
	busyTimeoutMS    = 5000
)

// closeResult runs one close operation and publishes its result to every
// concurrent and later caller.
type closeResult struct {
	once sync.Once
	err  error
}

func (result *closeResult) do(closeFunc func() error) error {
	result.once.Do(func() { result.err = closeFunc() })
	return result.err
}

// DB is the pooled SQLite database handle and persistence owner. It owns the
// database/sql lifecycle only; each operation explicitly leases a connScope.
type DB struct {
	// Timing safety metadata only; no default-build extra SQL or behavior.
	timingDatabasePath  string
	timingDatabaseKnown bool
	db                  *sql.DB
	ownsPool            bool
	foreignKeys         foreignKeyDiscipline
	lifecycleMu         sync.Mutex
	closed              bool
	activeScopes        sync.WaitGroup
	scopeCancels        map[*connScope]context.CancelFunc
	close               closeResult
	// factHooks are per-instance test seams; production leaves them nil. See
	// factQueryTestHooks in facts.go.
	factHooks factQueryTestHooks
	// actorOwnershipHooks are per-instance test seams; production leaves them
	// nil. See actorOwnershipTestHooks in actor_ownership.go.
	actorOwnershipHooks actorOwnershipTestHooks
}

// foreignKeyDiscipline is the closed selector for how a lease establishes
// PRAGMA foreign_keys, which is connection-local in SQLite and therefore a
// per-lease concern rather than a database-wide setting.
type foreignKeyDiscipline uint8

const (
	// foreignKeysPoolOwned is the zero value and applies to a pool this package
	// opened. The pool DSN already carries foreign_keys(1), so every connection
	// starts enforcing; a lease re-arms it anyway (see armForeignKeys) and never
	// restores anything on release, because ON is this pool's invariant.
	foreignKeysPoolOwned foreignKeyDiscipline = iota
	// foreignKeysPoolBorrowed applies to a caller-owned pool passed to
	// OpenBorrowed. Provenance needs enforcement for the duration of its own
	// lease, but the caller retains pool-configuration ownership, so the prior
	// connection-local value is captured and restored on release.
	foreignKeysPoolBorrowed
)

// pragmaControlTimeout bounds the out-of-band PRAGMA statements that capture and
// restore a borrowed connection's state. They are not the caller's operation, so
// they never inherit the caller's (possibly already expired) context.
const pragmaControlTimeout = time.Second

// sqlQueryer is the deliberately small package-internal SQL contract shared by
// the reducer and query implementations. It is satisfied by both *sql.Conn and
// *sql.Tx. Keeping this to the three standard database/sql methods avoids a
// second storage abstraction while allowing a caller to remain on a pinned
// connection when TEMP tables or PRAGMAs require connection affinity.
type sqlQueryer interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// sqlConnection also covers scope-owned connection lifecycle operations.
// Transaction adapters reject those operations: migration scopes only borrow
// Query/Exec/Prepare and never acquire or end the caller's transaction.
type sqlConnection interface {
	sqlQueryer
	PrepareContext(context.Context, string) (*sql.Stmt, error)
	Raw(func(any) error) error
	Close() error
}

// sqlRowScanner permits shared row decoders to accept *sql.Row and *sql.Rows.
type sqlRowScanner interface {
	Scan(...any) error
}

var (
	_ sqlQueryer = (*sql.Conn)(nil)
	_ sqlQueryer = (*sql.Tx)(nil)
)

// projectionTarget is a closed selector for complete static projection SQL
// variants. Identifiers are never caller data.
type projectionTarget uint8

const (
	projectionTargetLive projectionTarget = iota
	projectionTargetShadow
)

func (target projectionTarget) label() string {
	switch target {
	case projectionTargetLive:
		return "live projection"
	case projectionTargetShadow:
		return "shadow projection"
	default:
		panic("unknown projection target")
	}
}

// connScope is the package's connection-ownership contract. conn is pinned for
// the scope's lifetime; release returns it to database/sql exactly once.
type connScope struct {
	conn        sqlConnection
	stmts       map[stmtKey]*sql.Stmt
	cacheReplay bool
	// Valid only within the transaction that performed the fence check.
	assignmentFenceVerified bool
	replayRow               *replayScanRow
	replayAnchor            replayAnchorCache
	replayDecoded           *decodedReplayRow
	replayBatchSize         int
	replayObserver          func(replayObservation)
	replayCaller            string
	ctx                     context.Context
	projectionTarget        projectionTarget
	releaseOnce             sync.Once
	releaseFunc             func()
	cancelOnce              sync.Once
	cancelFunc              context.CancelFunc
	// restoreForeignKeysOff records that this lease turned PRAGMA foreign_keys ON
	// over a borrowed connection that arrived with it OFF, so release owes the
	// caller the OFF value back. It is written at bind and read at release, both
	// on the scope's owning goroutine.
	restoreForeignKeysOff bool
	// discarded marks a connection already poisoned for the pool. Nothing further
	// is executed on it.
	discarded        bool
	activationConfig *BorrowedActivationConfig
	cleanupCtx       context.Context
	cleanupCancel    context.CancelFunc
	activationPath   string
	// ephemeralStore marks a store that does not outlive this open — a
	// process-unique in-memory database. Activation skips the verified-as-of
	// ledger there (open_verified.go): there is no earlier verification for a
	// store that is re-created on every open.
	ephemeralStore bool
	// prefix is the verified-prefix trust armed for the whole-store verification
	// in progress (verified_prefix.go). It is the zero value, which trusts
	// nothing, everywhere else.
	prefix verifiedPrefixTrust
	// canonicalOperationsVisited and factContextOperationsVisited count the
	// operations the two canonical validators walked. They are written on the
	// scope's owning goroutine and read by tests to prove a trusted prefix was
	// skipped.
	canonicalOperationsVisited   int
	factContextOperationsVisited int
}

// BorrowedActivationConfig applies only while opening a borrowed store. Zero
// BusyTimeout preserves the compatibility policy; Observer is a per-invocation
// test seam and is nil in normal production wiring.
type BorrowedActivationConfig struct {
	BusyTimeout time.Duration
	Path        string
	Observer    func(string)
}

func (scope *connScope) release() {
	if scope == nil {
		return
	}
	scope.releaseOnce.Do(func() {
		_ = scope.closeStmts(projectionTargetLive, true)
		if scope.releaseFunc != nil {
			scope.releaseFunc()
		}
	})
}

// discard marks a leased connection unusable before releasing its scope. This
// is reserved for transaction-cleanup paths where returning the underlying
// SQLite connection to the pool could expose unknown transaction/PRAGMA state.
func (scope *connScope) discard() {
	if scope == nil || scope.conn == nil {
		return
	}
	_ = scope.closeStmts(projectionTargetLive, true)
	scope.markBad()
	scope.release()
}

// markBad poisons the underlying driver connection so database/sql retires it
// instead of returning it to the pool. This is the fail-closed action for any
// path that cannot prove the connection's transaction or PRAGMA state.
func (scope *connScope) markBad() {
	if scope == nil || scope.conn == nil {
		return
	}
	scope.discarded = true
	_ = scope.conn.Raw(func(any) error { return driver.ErrBadConn })
}

func (scope *connScope) cancel() {
	if scope == nil || scope.cancelFunc == nil {
		return
	}
	scope.cancelOnce.Do(scope.cancelFunc)
}

// bindScope is the sole runtime connection-ownership entry point. Every caller
// that needs TEMP state, a connection-local PRAGMA, or an explicit transaction
// uses the returned pinned connection until release.
func (db *DB) bindScope(ctx context.Context, target projectionTarget) (*connScope, error) {
	// A scope gets its own cancellation boundary so Close can stop only scopes
	// admitted through this DB, including scopes whose callers use Background.
	scopeCtx, cancel := context.WithCancel(ctx)
	connectionTiming := sqlTimingStart(ctx, "sql_conn")
	conn, err := db.db.Conn(scopeCtx)
	connectionTiming.finish(err)
	if err != nil {
		cancel()
		return nil, fmt.Errorf(
			"sqlite: lease database/sql connection: %w; caller cannot continue; "+
				"fix: release outstanding scopes, retry with a live context, or reopen the database after Close",
			err)
	}
	scope := &connScope{
		conn:             conn,
		ctx:              scopeCtx,
		projectionTarget: target,
		cancelFunc:       cancel,
	}

	// Admission and Close share lifecycleMu. A scope that wins this lock is
	// registered before Close snapshots cancellation callbacks; a scope that
	// loses returns its connection without touching the caller-owned pool.
	db.lifecycleMu.Lock()
	if db.closed {
		db.lifecycleMu.Unlock()
		scope.cancel()
		_ = conn.Close()
		return nil, closedScopeError()
	}
	if db.scopeCancels == nil {
		db.scopeCancels = make(map[*connScope]context.CancelFunc)
	}
	db.scopeCancels[scope] = cancel
	db.activeScopes.Add(1)
	db.lifecycleMu.Unlock()

	scope.releaseFunc = func() {
		db.releaseScope(scope)
	}
	if err := scope.armForeignKeys(db.foreignKeys); err != nil {
		scope.release()
		return nil, err
	}
	return scope, nil
}

// releaseScope removes a registered scope before invoking cancellation so an
// AfterFunc or another callback that re-enters DB lifecycle code cannot deadlock
// on lifecycleMu. It returns the connection before decrementing the drain count,
// so Close cannot close an owned pool while a released connection is in flight.
func (db *DB) releaseScope(scope *connScope) {
	db.lifecycleMu.Lock()
	_, registered := db.scopeCancels[scope]
	if registered {
		delete(db.scopeCancels, scope)
	}
	db.lifecycleMu.Unlock()
	if !registered {
		return
	}
	scope.restoreBorrowedPragmas()
	scope.cancel()
	_ = scope.conn.Close()
	db.activeScopes.Done()
}

func closedScopeError() error {
	return errors.New(
		"sqlite: lease database/sql connection: sql: database is closed; caller cannot continue; " +
			"fix: release outstanding scopes, retry with a live context, or reopen the database after Close")
}

// borrowConnScope binds a connection whose lifetime belongs to activation or
// preflight. Releasing the returned scope is intentionally a no-op.
func borrowConnScope(conn *sql.Conn, target projectionTarget) *connScope {
	return borrowConnScopeContext(context.Background(), conn, target)
}

func borrowConnScopeContext(ctx context.Context, conn *sql.Conn, target projectionTarget) *connScope {
	return &connScope{
		conn:             conn,
		ctx:              ctx,
		projectionTarget: target,
	}
}

// Close invalidates this DB instance exactly once. It first rejects future
// leases, then waits for already-pinned scopes to release before closing an
// owned pool. A borrowed DB only invalidates this local instance; its caller
// retains ownership of the supplied *sql.DB.
func (db *DB) Close() error {
	return db.close.do(func() error {
		db.lifecycleMu.Lock()
		db.closed = true
		cancels := make([]*connScope, 0, len(db.scopeCancels))
		for scope := range db.scopeCancels {
			cancels = append(cancels, scope)
		}
		db.lifecycleMu.Unlock()
		for _, scope := range cancels {
			scope.cancel()
		}
		db.activeScopes.Wait()
		if !db.ownsPool {
			return nil
		}
		if err := db.db.Close(); err != nil {
			return fmt.Errorf("sqlite.DB.Close: close database/sql pool: %w", err)
		}
		return nil
	})
}

// Open opens or creates dbPath, validates an existing journal before opening a
// write-capable activation connection, applies the schema idempotently, and
// returns a ready runtime pool. :memory: receives a process-unique shared-cache
// name so parallel opens remain isolated.
func Open(dbPath string, models []ptypes.ModelEntry) (*DB, error) {
	return openWithReplayObserver(dbPath, models, nil)
}

// openWithReplayObserver is the same production Open path, with an optional
// per-call measurement observer. It does not alter path selection.
func openWithReplayObserver(dbPath string, models []ptypes.ModelEntry, observer func(replayObservation)) (*DB, error) {
	target, err := resolveOpenTarget(dbPath)
	if err != nil {
		return nil, fmt.Errorf("sqlite.Open: resolve %q: %w", dbPath, err)
	}

	existingJournal := false
	if !target.isMemory {
		existed, err := existingDatabaseFile(target.path)
		if err != nil {
			return nil, fmt.Errorf("sqlite.Open: inspect path %q before read-only preflight: %w", target.path, err)
		}
		if existed {
			existingJournal, err = preflightExistingReadOnly(target, models, observer)
			if err != nil {
				return nil, fmt.Errorf("sqlite.Open: read-only startup preflight failed on %q: %w", target.display, err)
			}
		}
	}

	if target.isMemory {
		return openInMemory(target, models, observer)
	}
	return openFileBacked(target, existingJournal, models, observer)
}

// OpenBorrowed activates Provenance's schema on a caller-owned Modernc
// database/sql pool and returns a store that uses that exact pool. The caller
// retains all pool lifecycle and configuration ownership; DB.Close invalidates
// only this store instance and never closes the caller's pool. A file-backed
// caller remains required by the public borrowed-store API, but this package has
// no path bridge or second connection.
func OpenBorrowed(runtime *sql.DB, models []ptypes.ModelEntry) (*DB, error) {
	return OpenBorrowedContext(context.Background(), runtime, models, BorrowedActivationConfig{})
}

// OpenBorrowedContext carries ctx through pool acquisition and the one schema
// activation implementation. It never stores ctx on the returned DB.
func OpenBorrowedContext(ctx context.Context, runtime *sql.DB, models []ptypes.ModelEntry, config BorrowedActivationConfig) (*DB, error) {
	if ctx == nil {
		return nil, errors.New("sqlite.OpenBorrowedContext: nil context during activation; no store returned; fix: supply a live context")
	}
	if err := context.Cause(ctx); err != nil {
		return nil, err
	}
	if runtime == nil {
		return nil, errors.New("borrowed database/sql pool is nil")
	}
	if err := runtime.PingContext(ctx); err != nil {
		return nil, fmt.Errorf("ping borrowed database/sql pool: %w", err)
	}
	activationConn, err := runtime.Conn(ctx)
	if err != nil {
		return nil, fmt.Errorf("lease borrowed activation connection: %w", err)
	}
	activation := borrowConnScopeContext(ctx, activationConn, projectionTargetLive)
	timingPath, timingKnown := sqlTimingDatabase(ctx, activationConn)
	activation.activationPath = config.Path
	if config.BusyTimeout != 0 && config.BusyTimeout.Milliseconds() < 1 {
		_ = activationConn.Close()
		return nil, errors.New("sqlite.OpenBorrowedContext: activation tier below 1ms during open; no store returned; fix: supply at least 1ms")
	}
	policy := defaultActivationRetryPolicy()
	if config.BusyTimeout != 0 {
		policy.attemptBusyTimeout = config.BusyTimeout
	}
	if config.BusyTimeout != 0 || ctx.Done() != nil || config.Observer != nil {
		config.BusyTimeout = policy.attemptBusyTimeout
		activation.activationConfig = &config
	}
	defer activation.endCleanup()
	// A store whose schema, closed lookups, and version markers already match
	// this build needs no activation: beginning the write transaction here would
	// write nothing while starving every concurrent open of the same file of the
	// write lock. The probe behind activationWouldChangeNothing is read-only in
	// its structural half and at least as strict as activation — it also runs
	// activation's own integrity and replay-convergence checks, or skips them only
	// when the durable verified-as-of ledger (open_verified.go) proves the store
	// has not changed since the last time both passed. Its one write, on the path
	// that had to run those checks, is the ledger row a single bounded write
	// transaction commits. Any non-current or diverged store still reaches the
	// full activation below unchanged and is refused there. An installed observer
	// is an explicit request to watch the activation lifecycle, so it always runs
	// activation and keeps that seam's behaviour intact.
	if config.Observer == nil && activation.activationWouldChangeNothing(models) {
		if err := activationConn.Close(); err != nil {
			return nil, fmt.Errorf("return borrowed activation connection: %w", err)
		}
		return &DB{db: runtime, foreignKeys: foreignKeysPoolBorrowed, timingDatabasePath: timingPath, timingDatabaseKnown: timingKnown}, nil
	}
	// Activation rewrites busy_timeout and foreign_keys on this connection, which
	// belongs to the caller's pool. Snapshot both before the first attempt so the
	// connection goes back exactly as it arrived.
	restorePragmas, err := captureBorrowedActivationPragmas(activation)
	if err != nil {
		activation.markBad()
		_ = activationConn.Close()
		return nil, fmt.Errorf("activate borrowed database/schema: %w", err)
	}
	// The borrowed pool's file is shared by definition, so activation waits out a
	// concurrent activation or migration within the bounded budget instead of
	// failing this open on the first contended attempt.
	err = activateSchemaWithRetry(activation, models, policy)
	restoreErr := restorePragmas()
	closeErr := activationConn.Close()
	if err != nil {
		return nil, fmt.Errorf("activate borrowed database/schema: %w", errors.Join(err, restoreErr, closeErr))
	}
	if restoreErr != nil {
		return nil, restoreErr
	}
	if closeErr != nil {
		return nil, fmt.Errorf("return borrowed activation connection: %w", closeErr)
	}
	return &DB{db: runtime, foreignKeys: foreignKeysPoolBorrowed, timingDatabasePath: timingPath, timingDatabaseKnown: timingKnown}, nil
}

type openTarget struct {
	display       string
	path          string
	runtimeDSN    string
	activationDSN string
	readOnlyDSN   string
	isMemory      bool
}

// memoryDBCounter creates independent shared-cache names for :memory: opens.
var memoryDBCounter atomic.Uint64

func resolveOpenTarget(dbPath string) (openTarget, error) {
	if dbPath == "" {
		return openTarget{}, errors.New("database path is empty; supply a filesystem path, file: URI, or :memory:")
	}

	baseDSN, path, isMemory, err := normalizeSQLiteTarget(dbPath)
	if err != nil {
		return openTarget{}, err
	}
	writeMode := map[string]string(nil)
	if !isMemory {
		// Open has always been a read-write-create lifecycle API. Preserve that
		// contract even when a caller supplies a file: URI with a stale mode=ro.
		writeMode = map[string]string{"mode": "rwc"}
	}
	activationDSN, err := withSQLiteQuery(baseDSN, writeMode, []string{fmt.Sprintf("busy_timeout(%d)", busyTimeoutMS)})
	if err != nil {
		return openTarget{}, err
	}
	runtimePragmas := []string{
		fmt.Sprintf("busy_timeout(%d)", busyTimeoutMS),
		"foreign_keys(1)",
		"synchronous(NORMAL)",
	}
	if !isMemory {
		runtimePragmas = append(runtimePragmas, "journal_mode(WAL)")
	}
	runtimeDSN, err := withSQLiteQuery(baseDSN, writeMode, runtimePragmas)
	if err != nil {
		return openTarget{}, err
	}
	readOnlyDSN, err := withSQLiteQuery(baseDSN, map[string]string{"mode": "ro"}, nil)
	if err != nil {
		return openTarget{}, err
	}
	return openTarget{
		display:       dbPath,
		path:          path,
		runtimeDSN:    runtimeDSN,
		activationDSN: activationDSN,
		readOnlyDSN:   readOnlyDSN,
		isMemory:      isMemory,
	}, nil
}

// resolvePoolTarget remains the narrow testable target-selection seam. It
// returns the fully configured runtime DSN and the bounded connection count.
func resolvePoolTarget(dbPath string) (uri string, poolSize int, isMemory bool) {
	target, err := resolveOpenTarget(dbPath)
	if err != nil {
		return "", 0, false
	}
	if target.isMemory {
		return target.runtimeDSN, memoryPoolSize, true
	}
	return target.runtimeDSN, runtimePoolSize, false
}

func normalizeSQLiteTarget(dbPath string) (dsn, path string, isMemory bool, _ error) {
	if dbPath == ":memory:" {
		n := memoryDBCounter.Add(1)
		return fmt.Sprintf("file:provenance-memdb-%d?mode=memory&cache=shared", n), "", true, nil
	}
	if strings.HasPrefix(dbPath, "file:") {
		values, err := sqliteQueryValues(dbPath)
		if err != nil {
			return "", "", false, err
		}
		if values.Get("mode") == "memory" || strings.HasPrefix(strings.TrimPrefix(dbPath, "file:"), ":memory:") {
			return dbPath, "", true, nil
		}
		path, err := fileURIPath(dbPath)
		if err != nil {
			return "", "", false, err
		}
		return dbPath, path, false, nil
	}
	u := &url.URL{Scheme: "file", Path: filepath.ToSlash(dbPath)}
	return u.String(), dbPath, false, nil
}

func sqliteQueryValues(dsn string) (url.Values, error) {
	_, rawQuery, found := strings.Cut(dsn, "?")
	if !found {
		return make(url.Values), nil
	}
	values, err := url.ParseQuery(rawQuery)
	if err != nil {
		return nil, fmt.Errorf("parse SQLite URI query: %w", err)
	}
	return values, nil
}

// withSQLiteQuery preserves all caller-provided URI fields while replacing only
// explicit keys such as mode and appending connection initialization PRAGMAs.
func withSQLiteQuery(dsn string, replace map[string]string, pragmas []string) (string, error) {
	base, _, _ := strings.Cut(dsn, "?")
	values, err := sqliteQueryValues(dsn)
	if err != nil {
		return "", err
	}
	for key, value := range replace {
		values.Del(key)
		if value != "" {
			values.Set(key, value)
		}
	}
	for _, pragma := range pragmas {
		values.Add("_pragma", pragma)
	}
	encoded := values.Encode()
	if encoded == "" {
		return base, nil
	}
	return base + "?" + encoded, nil
}

func fileURIPath(dsn string) (string, error) {
	raw, _, _ := strings.Cut(strings.TrimPrefix(dsn, "file:"), "?")
	if strings.HasPrefix(raw, "//") {
		u, err := url.Parse(dsn)
		if err != nil {
			return "", fmt.Errorf("parse file URI: %w", err)
		}
		if u.Host != "" && u.Host != "localhost" {
			return "", fmt.Errorf("file URI host %q is unsupported for local preflight; use a local file: URI or path", u.Host)
		}
		if u.Path == "" {
			return "", errors.New("file URI contains no filesystem path")
		}
		return u.Path, nil
	}
	path, err := url.PathUnescape(raw)
	if err != nil {
		return "", fmt.Errorf("decode file URI path: %w", err)
	}
	if path == "" {
		return "", errors.New("file URI contains no filesystem path")
	}
	return path, nil
}

func existingDatabaseFile(path string) (bool, error) {
	info, err := os.Stat(path)
	if err == nil {
		if info.IsDir() {
			return false, fmt.Errorf("database path is a directory")
		}
		return info.Size() > 0, nil
	}
	if os.IsNotExist(err) {
		return false, nil
	}
	return false, err
}

func openConfiguredSQLDB(dsn string, maxConns int) (*sql.DB, error) {
	db, err := sql.Open(sqliteDriverName, dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(maxConns)
	db.SetMaxIdleConns(maxConns)
	if err := db.PingContext(context.Background()); err != nil {
		_ = db.Close()
		return nil, err
	}
	return db, nil
}

func openInMemory(target openTarget, models []ptypes.ModelEntry, observer func(replayObservation)) (*DB, error) {
	runtime, err := openConfiguredSQLDB(target.runtimeDSN, memoryPoolSize)
	if err != nil {
		return nil, fmt.Errorf("open in-memory runtime pool %q: %w", target.display, err)
	}
	activationConn, err := runtime.Conn(context.Background())
	if err != nil {
		_ = runtime.Close()
		return nil, fmt.Errorf("lease in-memory activation connection %q: %w", target.display, err)
	}
	activation := borrowConnScope(activationConn, projectionTargetLive)
	activation.replayObserver = observer
	// A process-unique memory database never outlives the open that created it, so
	// there is no earlier verification for the verified-as-of ledger to accelerate
	// and activation does not create it here (open_verified.go). That keeps the
	// in-memory activation path at its previous cost instead of spending it on a
	// per-table trigger set nothing can ever read.
	activation.ephemeralStore = true
	// A process-unique memory database has no other writer, so there is nothing to
	// wait for beyond the single attempt's own busy timeout.
	if err := activateSchema(activation, models, defaultActivationRetryPolicy()); err != nil {
		_ = activationConn.Close()
		_ = runtime.Close()
		return nil, fmt.Errorf("activate in-memory database %q: %w", target.display, err)
	}
	if err := activationConn.Close(); err != nil {
		_ = runtime.Close()
		return nil, fmt.Errorf("return in-memory activation connection %q: %w", target.display, err)
	}
	return &DB{db: runtime, ownsPool: true, timingDatabaseKnown: true}, nil
}

func openFileBacked(target openTarget, existingJournal bool, models []ptypes.ModelEntry, observer func(replayObservation)) (*DB, error) {
	activationDB, err := openConfiguredSQLDB(target.activationDSN, 1)
	if err != nil {
		return nil, fmt.Errorf("open activation connection for %q: %w", target.display, err)
	}
	activationConn, err := activationDB.Conn(context.Background())
	if err != nil {
		_ = activationDB.Close()
		return nil, fmt.Errorf("lease activation connection for %q: %w", target.display, err)
	}
	activation := borrowConnScope(activationConn, projectionTargetLive)
	activation.replayObserver = observer
	timingPath, timingKnown := sqlTimingDatabase(context.Background(), activationConn)

	actualExisting, err := activation.tableExists("journal")
	if err == nil && actualExisting != existingJournal {
		err = fmt.Errorf("schema changed between read-only preflight (journal=%t) and activation (journal=%t); retry after concurrent schema work finishes", existingJournal, actualExisting)
	}
	if err == nil {
		// The read-only preflight above already validated an existing store; the
		// probe decides whether activation could still change anything. A current,
		// converged file skips the write transaction entirely (no write lock),
		// while a non-current or diverged file keeps today's activation
		// byte-for-byte (and is refused there exactly as before).
		if !activation.activationWouldChangeNothing(models) {
			// A file-backed open contends with any other process holding this path's
			// write lock, so it shares the borrowed path's bounded activation budget.
			err = activateSchemaWithRetry(activation, models, defaultActivationRetryPolicy())
		}
	}
	if err == nil {
		// Pre-existing, deliberately left as is: these two pragmas run after the
		// activation budget, so two processes creating the SAME new file can still
		// race the journal-mode switch and surface SQLite's own non-actionable
		// "delete, want wal" mismatch. Folding them into the budget would mean
		// retrying the entire schema activation (O(journal) replay included) to
		// redo one pragma, and widening the retry surface past the single
		// sanctioned exception; the right fix is a narrower journal-mode
		// reconciliation, which is out of scope for this contention fix.
		err = activation.enableWAL()
	}
	if err == nil {
		err = activation.setSynchronousNormal()
	}
	closeErr := activationConn.Close()
	poolCloseErr := activationDB.Close()
	if err != nil {
		return nil, fmt.Errorf("activate file database %q: %w", target.display, err)
	}
	if closeErr != nil {
		return nil, fmt.Errorf("close activation connection for %q: %w", target.display, closeErr)
	}
	if poolCloseErr != nil {
		return nil, fmt.Errorf("close activation pool for %q: %w", target.display, poolCloseErr)
	}

	runtime, err := openConfiguredSQLDB(target.runtimeDSN, runtimePoolSize)
	if err != nil {
		return nil, fmt.Errorf("open runtime pool for %q: %w", target.display, err)
	}
	return &DB{db: runtime, ownsPool: true, timingDatabasePath: timingPath, timingDatabaseKnown: timingKnown}, nil
}

// activationRetryPolicy bounds a contended schema activation. attemptBusyTimeout
// is the connection-local SQLite busy wait each attempt gets (SQLite's own
// contention wait, honoured because activation now begins with BEGIN IMMEDIATE);
// ceiling bounds the total wall time spent across attempts, and the delays shape
// the backoff between them. Values are injectable so contention tests can pin the
// ceiling behaviour without waiting the production budget.
type activationRetryPolicy struct {
	attemptBusyTimeout time.Duration
	ceiling            time.Duration
	initialDelay       time.Duration
	maxDelay           time.Duration
}

// defaultActivationRetryPolicy is the production activation budget: SQLite's
// standard busy_timeout per attempt, retried with backoff for up to 30 seconds so
// a concurrent migrator holding the shared file's write lock across several
// busy_timeout windows delays this open instead of failing it.
func defaultActivationRetryPolicy() activationRetryPolicy {
	return activationRetryPolicy{
		attemptBusyTimeout: busyTimeoutMS * time.Millisecond,
		ceiling:            30 * time.Second,
		initialDelay:       10 * time.Millisecond,
		maxDelay:           time.Second,
	}
}

// activateSchemaWithRetry runs activation against a database file that other
// processes or pools may be writing. A single attempt already waits out ordinary
// contention inside SQLite (attemptBusyTimeout); the loop exists only for the
// case where a concurrent activation or migration holds the write lock longer
// than one busy window. Retrying is safe because a failed attempt commits
// nothing: runScopedTransaction rolls back on every error path and the pragmas
// are re-applied at the head of each attempt.
//
// This is not a general storage retry framework, and it is not a substitute for
// busy_timeout: it is the bounded outer wait for exactly one operation, whose
// per-attempt wait is still SQLite's. See TESTING.md, "Waiting and retries":
// activation is the single sanctioned exception, and it does not extend to
// storage operations, which still make one inner attempt.
//
// Borrowed context callers also bound cleanup within the supplied busy tier.
func activateSchemaWithRetry(scope *connScope, models []ptypes.ModelEntry, policy activationRetryPolicy) error {
	started := time.Now()
	deadline := started.Add(policy.ceiling)
	// A non-positive delay would turn the bounded wait into a spin, so the backoff
	// always starts at a real duration.
	delay := max(policy.initialDelay, time.Millisecond)
	var lastErr error
	for attempt := 1; ; attempt++ {
		if cause := context.Cause(scope.ctx); cause != nil {
			return scope.activationCancelled(attempt-1, cause)
		}
		if attempt > 1 && !time.Now().Before(deadline) {
			return activationContendedError(scope, policy, attempt-1, time.Since(started), lastErr)
		}
		scope.endCleanup()
		err := activateSchema(scope, models, policy)
		lastErr = err
		if err == nil {
			return nil
		}
		if isBusyError(err) {
			scope.observeActivation("contended")
		}
		if cause := context.Cause(scope.ctx); cause != nil {
			return scope.activationCancelled(attempt, errors.Join(cause, err))
		}
		if scope.discarded {
			return err
		}
		if !isBusyError(err) {
			return err
		}
		if !time.Now().Before(deadline) {
			return activationContendedError(scope, policy, attempt, time.Since(started), err)
		}
		scope.observeActivation("backoff")
		timer := time.NewTimer(min(delay, time.Until(deadline)))
		select {
		case <-scope.ctx.Done():
			timer.Stop()
			return scope.activationCancelled(attempt, errors.Join(context.Cause(scope.ctx), err))
		case <-timer.C:
		}
		delay *= 2
		if policy.maxDelay > 0 && delay > policy.maxDelay {
			delay = policy.maxDelay
		}
	}
}

func (scope *connScope) observeActivation(phase string) {
	if scope.activationConfig != nil && scope.activationConfig.Observer != nil {
		scope.activationConfig.Observer(phase)
	}
}

func (scope *connScope) activationCancelled(attempts int, cause error) error {
	target, _ := activationTargetDisplay(scope)
	return fmt.Errorf("activate SQLite schema on %s: caller cancelled after %d attempt(s): %w; where: internal/sqlite.activateSchemaWithRetry, startup activation; impact: no tracker returned; any uncertain transaction or restoration state is reported in the cause and its connection retired; fix: retry with a live context after checking the store", target, attempts, cause)
}

// cleanupContext is shared by rollback and verified restoration for the final
// attempt, never a fresh budget for each cleanup statement. Earlier completed
// attempts finish cleanup before the next attempt can start.
func (scope *connScope) cleanupContext() context.Context {
	if scope.cleanupCtx == nil {
		budget := pragmaControlTimeout
		if scope.activationConfig != nil {
			budget = min(100*time.Millisecond, scope.activationConfig.BusyTimeout/5)
		}
		scope.cleanupCtx, scope.cleanupCancel = context.WithTimeout(context.Background(), budget)
	}
	return scope.cleanupCtx
}

func (scope *connScope) endCleanup() {
	if scope.cleanupCancel != nil {
		scope.cleanupCancel()
	}
	scope.cleanupCtx, scope.cleanupCancel = nil, nil
}

// activationContendedError reports an exhausted activation budget in the terms
// the operator needs: which file, how long was spent, what is holding it, that
// nothing was written, and how to clear it.
func activationContendedError(scope *connScope, policy activationRetryPolicy, attempts int, elapsed time.Duration, last error) error {
	target, resolved := activationTargetDisplay(scope)
	// The budget bounds when the last attempt may START, so the measured elapsed
	// time legitimately exceeds it by up to one attempt plus one backoff delay.
	// Report what was actually spent and name the budget separately rather than
	// implying the two are the same number.
	identify := ""
	if resolved {
		identify = fmt.Sprintf(", or identify the holder with `fuser %s` (or `lsof %s`) and stop it before retrying", target, target)
	}
	return fmt.Errorf(
		"activate SQLite schema on %s: gave up after %s; budget %s; %d attempt(s) with the database still locked (%w) — "+
			"where: internal/sqlite.activateSchemaWithRetry, startup schema activation; "+
			"why: another process or pool held this file's write lock for the whole budget, most likely a concurrent migrator "+
			"activating the same database; "+
			"impact: this open failed and no schema or seed row was written, because every attempt rolled back; "+
			"fix: wait for the other writer to finish and retry the open%s",
		target, elapsed.Round(time.Millisecond), policy.ceiling, attempts, last, identify,
	)
}

// activationTargetDisplay names the contended file for operator-facing errors.
// It asks SQLite itself so a borrowed pool, whose path this package never sees,
// still reports a real path. It runs only on a failure path.
func activationTargetDisplay(scope *connScope) (display string, resolved bool) {
	if scope.activationPath != "" {
		return scope.activationPath, true
	}
	if scope.activationConfig != nil {
		return "the activating SQLite database", false
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	var file string
	if err := scope.conn.QueryRowContext(ctx, "SELECT file FROM pragma_database_list WHERE name = 'main'").Scan(&file); err != nil || file == "" {
		return "the activating SQLite database", false
	}
	return file, true
}

func activateSchema(scope *connScope, models []ptypes.ModelEntry, policy activationRetryPolicy) error {
	busyTier := policy.attemptBusyTimeout
	if scope.activationConfig != nil {
		busyTier = busyTier / 5 * 4
		if deadline, ok := scope.ctx.Deadline(); ok {
			busyTier = min(busyTier, max(0, time.Until(deadline))/5*4)
		}
	}
	if err := scope.applyActivationPragmas(busyTier); err != nil {
		return err
	}
	// BEGIN IMMEDIATE, not BEGIN. Activation reads before it writes (~30 CREATE
	// TABLE IF NOT EXISTS statements precede the reference-data seeding), and a
	// deferred transaction would take the read lock first and then need a
	// read-to-write promotion, on which SQLite never invokes the busy handler:
	// contention would fail instantly and bypass busy_timeout entirely.
	//
	// Tradeoff, accepted deliberately: taking the write lock at BEGIN holds it
	// for the read-only integrity and replay probes too, lengthening the lock
	// hold. Those probes are not hoisted out of the transaction because
	// activation's contract is that the schema, its verification, and the replay
	// commit or roll back together; verifying outside the write lock would
	// validate a snapshot that another writer could invalidate before COMMIT.
	operation := func() error {
		if err := requireCurrentIDFormat(scope.ctx, scope.conn, scope.activationPath); err != nil {
			return err
		}
		if err := initializeEmptyIDFormat(scope.ctx, scope.conn); err != nil {
			return err
		}
		prefixTableExisted, err := scope.tableExists(verifiedPrefixTable)
		if err != nil {
			return fmt.Errorf("inspect verified prefix before schema activation: %w", err)
		}
		scope.observeActivation("schema")
		if err := scope.ensureSchema(models); err != nil {
			return fmt.Errorf("apply schema: %w", err)
		}
		// ensureSchema installed the per-table vector tables and this build's
		// trigger bodies. If the ledger still proves the store as it stands — the
		// ordinary case for a v3 store being upgraded, and for a structural repair
		// that changed no data — adopt that proof instead of re-verifying the whole
		// journal. Adoption never advances verified_count or verified_at.
		if adopted, err := scope.adoptCurrentVerifiedLedger(!prefixTableExisted); err != nil {
			return err
		} else if adopted {
			return nil
		}
		// The whole-store verification below may trust the verified journal
		// prefix and validate only the rows above it (verified_prefix.go). The
		// trust is resolved inside this write transaction, so it describes the
		// state the verification reads, and it is disarmed before the ledger is
		// rewritten.
		releasePrefix := scope.trustVerifiedPrefix()
		defer releasePrefix()
		if err := scope.verifyIntegrity(); err != nil {
			return fmt.Errorf("whole-journal integrity: %w", err)
		}
		scope.replayCaller = "locked_activation"
		_, replayErr := scope.replayProjectionsVerifiedFactContexts(false)
		scope.replayCaller = ""
		if replayErr != nil {
			return fmt.Errorf("journal replay: %w", replayErr)
		}
		releasePrefix()
		// The ledger is written in THIS transaction, after the same verification
		// activation just ran, so the durable "verified as of" record and the
		// writes that make it true commit or roll back together.
		if err := scope.writeVerifiedLedger(); err != nil {
			return err
		}
		return nil
	}
	scope.observeActivation("attempt")
	var err error
	if scope.activationConfig != nil {
		err = runScopedTransaction(scope.ctx, scope.conn, "BEGIN IMMEDIATE", operation, scope)
		// The caller's captured PRAGMAs are restored once by OpenBorrowedContext.
		return err
	}
	err = runImmediateTransaction(scope.ctx, scope.conn, operation)
	restoreErr := scope.enableForeignKeys()
	if err != nil {
		if restoreErr != nil {
			return errors.Join(err, fmt.Errorf("restore foreign key enforcement: %w", restoreErr))
		}
		return err
	}
	return restoreErr
}

// runTransaction executes one explicit SQLite transaction on a pinned
// connection. It is intentionally small: callers retain standard database/sql
// operations and use this only where transaction SQL must share conn-local state.
// limitTransactionBusyTimeout bounds SQLite's synchronous busy handler by the
// caller's deadline. modernc can report a canceled ExecContext while SQLite is
// still waiting under a longer busy_timeout; capping the connection-local value
// lets BEGIN finish with a definite SQLite error before that deadline and avoids
// leaving an invisible pending write transaction on the pinned connection.
// It returns a rearm closure and a restore closure. The rearm closure caps the
// connection's busy_timeout at the deadline remaining AT CALL TIME — the retry
// loop in runScopedTransaction calls it before every attempt, because arming
// only once would let an attempt started near the deadline block a further full
// initial budget past it. The restore closure puts the original value back and
// runs exactly once, however many times rearm lowered the value in between.
// The third closure is a contention probe for the moment AFTER the caller's
// deadline has expired without SQLITE_BUSY ever surfacing: the driver's context
// watcher can interrupt a BEGIN while SQLite is still waiting for the writer
// lock, so the interrupted attempt reports only the context error even though
// the wait was genuinely contended. The probe re-attempts the BEGIN with a zero
// busy budget on an independent bounded context — an instant refusal proves the
// lock is (still) held and returns that SQLite error as evidence; an instant
// success is rolled back and returns nil. Consumers classify contention from
// the error chain, so the evidence must be present whenever contention was
// real.
func limitTransactionBusyTimeout(ctx context.Context, conn sqlQueryer) (func() error, func() error, func(string) (error, error), error) {
	noop := func() error { return nil }
	deadline, hasDeadline := ctx.Deadline()
	if !hasDeadline {
		return noop, noop, nil, nil
	}
	if time.Until(deadline) <= 0 {
		return nil, nil, nil, ctx.Err()
	}

	controlCtx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	var previousMS int
	if err := conn.QueryRowContext(controlCtx, "PRAGMA busy_timeout").Scan(&previousMS); err != nil {
		return nil, nil, nil, fmt.Errorf("read SQLite busy timeout before transaction: %w", err)
	}
	armedMS := previousMS
	rearm := func() error {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return ctx.Err()
		}
		limitMS := int(remaining.Milliseconds())
		if limitMS < 1 {
			limitMS = 1
		}
		// Only ever lower the budget: the remaining deadline shrinks
		// monotonically, and a standing value already below it needs no cap.
		if limitMS >= armedMS {
			return nil
		}
		armCtx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		// Record the lowered value BEFORE the Exec: if the statement applies but
		// its result is lost (armCtx expiring after SQLite ran it), restore must
		// still put the original budget back rather than short-circuit and
		// return a capped connection to the pool.
		armedMS = limitMS
		if _, err := conn.ExecContext(armCtx, fmt.Sprintf("PRAGMA busy_timeout=%d", limitMS)); err != nil {
			return fmt.Errorf("limit SQLite busy timeout to caller deadline: %w", err)
		}
		return nil
	}
	restore := func() error {
		if armedMS == previousMS {
			return nil
		}
		restoreCtx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if _, err := conn.ExecContext(restoreCtx, fmt.Sprintf("PRAGMA busy_timeout=%d", previousMS)); err != nil {
			return fmt.Errorf("restore SQLite busy timeout to %dms: %w", previousMS, err)
		}
		armedMS = previousMS
		return nil
	}
	// probeContention must be TERMINAL: it zeroes armedMS, and rearm only ever
	// lowers, so no later attempt could restore a usable busy budget. Every
	// caller returns immediately after probing. It reports (evidence, fault):
	// evidence is a SQLite busy error proving the lock is held right now;
	// fault is a probe failure the caller must surface — above all a ROLLBACK
	// failure after a successful probe BEGIN, which would otherwise return a
	// write-locked connection to the pool and starve every other writer.
	probeContention := func(begin string) (error, error) {
		probeCtx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		// armedMS is recorded before the Exec for the same reason rearm does
		// it: restore must run even if the lowering statement's result is lost.
		armedMS = 0
		if _, err := conn.ExecContext(probeCtx, "PRAGMA busy_timeout=0"); err != nil {
			return nil, nil
		}
		probeTiming := sqlTimingStart(ctx, "begin_probe")
		_, beginErr := conn.ExecContext(probeCtx, begin)
		probeTiming.finish(beginErr)
		if beginErr == nil {
			rollbackTiming := sqlTimingStart(ctx, "rollback_probe")
			_, rollbackErr := conn.ExecContext(probeCtx, "ROLLBACK")
			rollbackTiming.finish(rollbackErr)
			if rollbackErr != nil {
				return nil, fmt.Errorf("roll back the post-deadline contention probe's transaction: %w", rollbackErr)
			}
			return nil, nil
		}
		if isBusyError(beginErr) {
			return beginErr, nil
		}
		return nil, nil
	}
	if err := rearm(); err != nil {
		return nil, nil, nil, err
	}
	return rearm, restore, probeContention, nil
}

func runScopedTransaction(ctx context.Context, conn sqlQueryer, begin string, operation func() error, activation ...*connScope) (err error) {
	return runScopedTransactionWithPolicy(ctx, conn, begin, operation, false, activation...)
}

const singleRegistrationAttempt = true

// runScopedTransactionWithPolicy preserves the registration contract when
// singleAttempt is set: SQLite owns one busy tier,
// even when a caller has a longer deadline. Other transaction callers retain
// their existing deadline-driven policy.
func runScopedTransactionWithPolicy(ctx context.Context, conn sqlQueryer, begin string, operation func() error, singleAttempt bool, activation ...*connScope) (err error) {
	return runScopedTransactionWithCleanup(ctx, conn, begin, operation, singleAttempt, nil, activation...)
}

func runRegistrationTransaction(scope *connScope, operation func() error) error {
	return runScopedTransactionWithCleanup(scope.ctx, scope.conn, "BEGIN IMMEDIATE", operation, singleRegistrationAttempt, scope)
}

func runScopedTransactionWithCleanup(ctx context.Context, conn sqlQueryer, begin string, operation func() error, singleAttempt bool, registrationScope *connScope, activation ...*connScope) (err error) {
	var activationScope *connScope
	if len(activation) != 0 {
		activationScope = activation[0]
	}
	rearmBusyTimeout, restoreBusyTimeout := func() error { return nil }, func() error { return nil }
	var probeContention func(string) (error, error)
	// Activation already owns its tier and the outer retry. Do not widen it,
	// introduce nested BEGIN retries, or start independent one-second cleanups.
	if activationScope == nil {
		rearmBusyTimeout, restoreBusyTimeout, probeContention, err = limitTransactionBusyTimeout(ctx, conn)
	}
	if err != nil {
		if registrationScope != nil {
			registrationScope.markBad()
			err = fmt.Errorf("registration connection setup failed; connection retired because its state may be uncertain; inspect the store before retrying: %w", err)
		}
		return err
	}
	defer func() {
		if restoreErr := restoreBusyTimeout(); restoreErr != nil {
			if registrationScope != nil {
				registrationScope.markBad()
				restoreErr = fmt.Errorf("registration connection state uncertain; connection retired; inspect the store before retrying: %w", restoreErr)
			}
			if err == nil {
				err = restoreErr
			} else {
				err = errors.Join(err, restoreErr)
			}
		}
	}()
	backoff := 2 * time.Millisecond
	var lastBusy error
	beginTiming := sqlTimingStart(ctx, "begin_wait")
	beginFinished := false
	var transactionTiming sqlTimingSpan
	defer func() {
		if !beginFinished {
			beginTiming.finish(err)
		}
	}()
	for {
		if activationScope != nil {
			if cause := context.Cause(ctx); cause != nil {
				return cause
			}
		}
		attemptTiming := sqlTimingStart(ctx, "begin_attempt")
		_, err = conn.ExecContext(ctx, begin)
		attemptTiming = attemptTiming.stop()
		if err == nil {
			transactionTiming = attemptTiming.next("transaction_scope")
			beginTiming = beginTiming.endedAt(attemptTiming)
		}
		attemptTiming.finish(err)
		if err == nil {
			break
		}
		if activationScope != nil {
			rollbackTiming := sqlTimingStart(ctx, "rollback_begin_cleanup")
			_, rollbackErr := conn.ExecContext(activationScope.cleanupContext(), "ROLLBACK")
			rollbackTiming.finish(rollbackErr)
			if rollbackErr != nil && !strings.Contains(rollbackErr.Error(), "no transaction is active") {
				activationScope.markBad()
				return errors.Join(err, fmt.Errorf("activation BEGIN outcome uncertain; rollback failed and connection retired: %w; fix: inspect the store before retrying", rollbackErr))
			}
			return err
		}
		// database/sql may report a context deadline while a driver is completing
		// BEGIN on the pinned connection. Clear that possible transaction with an
		// independent bounded context so a timed-out contender cannot retain a
		// write lock and starve the writer that it was contending with.
		rollbackCtx, cancel := context.WithTimeout(context.Background(), time.Second)
		rollbackTiming := sqlTimingStart(ctx, "rollback_begin_cleanup")
		_, rollbackErr := conn.ExecContext(rollbackCtx, "ROLLBACK")
		rollbackTiming.finish(rollbackErr)
		cancel()
		if registrationScope != nil && rollbackErr != nil && !strings.Contains(rollbackErr.Error(), "no transaction is active") {
			registrationScope.markBad()
			return errors.Join(err, fmt.Errorf("registration BEGIN outcome uncertain; rollback failed and connection retired; inspect the store before retrying: %w", rollbackErr))
		}
		if !isBusyError(err) {
			if singleAttempt {
				// Registration never re-enters BEGIN, even for the otherwise
				// harmless contention-evidence probe used by other callers.
				return errors.Join(err, ctx.Err())
			}
			// The deadline can interrupt an attempt while SQLite is still
			// waiting for the writer lock, so a contended wait can end with
			// only the context error. Consumers classify contention from the
			// error chain, so attach the evidence: the busy error an earlier
			// attempt observed, or failing that, an instant zero-budget probe
			// of the same BEGIN that proves the lock is still held. Gated on
			// the error itself being the context's — a hard SQLite fault
			// (FULL, IOERR, CORRUPT) that lands as the deadline expires must
			// surface as that fault, never dressed up as contention.
			if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
				if lastBusy != nil {
					return errors.Join(err, lastBusy)
				}
				if probeContention != nil {
					evidence, probeFault := probeContention(begin)
					if probeFault != nil {
						return errors.Join(err, probeFault)
					}
					if evidence != nil {
						return errors.Join(err, evidence)
					}
				}
			}
			return err
		}
		lastBusy = err
		if singleAttempt {
			return errors.Join(err, ctx.Err())
		}
		// Callers without a deadline keep the pre-existing contract: one attempt
		// under the standing busy_timeout, busy surfaced as-is — even when their
		// context is already cancelled.
		if _, hasDeadline := ctx.Deadline(); !hasDeadline {
			return err
		}
		// A caller deadline is the authoritative contention bound, and the busy
		// handler is only an implementation detail of waiting under it: modernc
		// can give up before its armed busy budget elapses, so a single BEGIN
		// attempt would surface SQLITE_BUSY while the caller's budget still has
		// tens of milliseconds left. Retry until the deadline actually expires;
		// once it has, the deadline is the cause and the busy result is just how
		// the loss was reported, so return the typed context error joined with
		// the SQLite error to keep the contention detail inspectable.
		if ctxErr := ctx.Err(); ctxErr != nil {
			return errors.Join(ctxErr, err)
		}
		// Capped exponential backoff: a connection whose standing busy_timeout is
		// zero returns busy without the handler waiting at all, and a fixed short
		// cadence would turn this loop into a write-lock probe storm against the
		// very owner it is waiting for.
		select {
		case <-ctx.Done():
			return errors.Join(ctx.Err(), err)
		case <-time.After(backoff):
		}
		if backoff < 25*time.Millisecond {
			backoff *= 2
			if backoff > 25*time.Millisecond {
				backoff = 25 * time.Millisecond
			}
		}
		// Re-arm to the deadline remaining NOW: an attempt armed with the
		// initial budget could otherwise block a full extra budget past the
		// deadline (~2x the promised bound).
		if rearmErr := rearmBusyTimeout(); rearmErr != nil {
			return errors.Join(rearmErr, err)
		}
	}
	// Start at the successful BEGIN return, before recording aggregate wait.
	beginTiming.finish(nil)
	beginFinished = true
	committed := false
	commitAttempted := false
	defer func() {
		if committed {
			return
		}
		// The caller's context can be canceled precisely because the transaction
		// needs to abort. Use a fresh bounded context to guarantee cleanup on the
		// connection rather than leaving it write-locked after cancellation.
		var rollbackCtx context.Context
		cancel := func() {}
		if activationScope != nil {
			rollbackCtx = activationScope.cleanupContext()
		} else {
			rollbackCtx, cancel = context.WithTimeout(context.Background(), time.Second)
		}
		rollbackTiming := sqlTimingStart(ctx, "rollback")
		_, rollbackErr := conn.ExecContext(rollbackCtx, "ROLLBACK")
		rollbackTiming = rollbackTiming.stop()
		transactionTiming = transactionTiming.endedAt(rollbackTiming)
		rollbackTiming.finish(rollbackErr)
		outcome := "rolled_back"
		if commitAttempted {
			outcome = "commit_error_rolled_back"
		}
		if rollbackErr != nil {
			if registrationScope != nil {
				registrationScope.markBad()
				rollbackErr = fmt.Errorf("registration transaction outcome uncertain; connection retired; inspect the store before retrying: %w", rollbackErr)
			}
			outcome = "rollback_error"
		}
		transactionTiming.outcome(outcome)
		cancel()
		if rollbackErr != nil {
			if activationScope != nil {
				activationScope.markBad()
				rollbackErr = fmt.Errorf("activation transaction outcome uncertain; connection retired; inspect the store before retrying: %w", rollbackErr)
			}
			if err == nil {
				err = fmt.Errorf("rollback uncommitted SQLite transaction: %w", rollbackErr)
			} else {
				err = errors.Join(err, fmt.Errorf("rollback failed: %w", rollbackErr))
			}
		} else if activationScope != nil && commitAttempted {
			err = errors.Join(err, errors.New("activation rollback confirmed after failed commit; this attempt did not commit; fix: retry the open after resolving the reported commit error"))
		}
	}()
	bodyTiming := sqlTimingStart(ctx, "body")
	err = operation()
	bodyTiming.finish(err)
	if err != nil {
		return err
	}
	if activationScope != nil {
		if cause := context.Cause(ctx); cause != nil {
			return cause
		}
	}
	commitAttempted = true
	commitTiming := sqlTimingStart(ctx, "commit")
	_, err = conn.ExecContext(ctx, "COMMIT")
	commitTiming = commitTiming.stop()
	if err == nil {
		transactionTiming = transactionTiming.endedAt(commitTiming)
	}
	commitTiming.finish(err)
	if err != nil {
		if activationScope != nil {
			return fmt.Errorf("commit SQLite activation transaction failed: %w; where: internal/sqlite.runScopedTransaction, startup commit; impact: no tracker returned, transaction outcome depends on the reported rollback result; fix: inspect the store if rollback is uncertain before retrying", err)
		}
		return fmt.Errorf("commit SQLite transaction: %w", err)
	}
	committed = true
	transactionTiming.outcome("committed")
	return nil
}

// runImmediateTransaction owns the explicit BEGIN IMMEDIATE pattern used where
// read-before-write checks must hold SQLite write ownership on this exact
// connection. It is not a generic storage framework.
func runImmediateTransaction(ctx context.Context, conn sqlQueryer, operation func() error) error {
	return runScopedTransaction(ctx, conn, "BEGIN IMMEDIATE", operation)
}

// Pragmas --------------------------------------------------------------------

// readForeignKeysPragma reports this connection's current connection-local
// foreign-key enforcement state.
func readForeignKeysPragma(ctx context.Context, conn sqlQueryer) (bool, error) {
	var enabled int
	if err := conn.QueryRowContext(ctx, "PRAGMA foreign_keys").Scan(&enabled); err != nil {
		return false, fmt.Errorf(
			"sqlite: read PRAGMA foreign_keys on the leased connection: %w; "+
				"where: internal/sqlite, connection lease; impact: this operation cannot establish or restore "+
				"foreign-key enforcement and is refused rather than run unenforced; "+
				"fix: verify the pool's connections are live and retry", err)
	}
	return enabled != 0, nil
}

// readBusyTimeoutPragma reports this connection's current busy-timeout budget in
// milliseconds.
func readBusyTimeoutPragma(ctx context.Context, conn sqlQueryer) (int64, error) {
	var busyTimeoutMS int64
	if err := conn.QueryRowContext(ctx, "PRAGMA busy_timeout").Scan(&busyTimeoutMS); err != nil {
		return 0, fmt.Errorf(
			"sqlite: read PRAGMA busy_timeout on the leased connection: %w; "+
				"where: internal/sqlite, connection lease; impact: this operation cannot prove the connection's "+
				"contention budget, so the connection's configuration cannot be established or restored; "+
				"fix: verify the pool's connections are live and retry", err)
	}
	return busyTimeoutMS, nil
}

// pragmaOnOff renders a boolean pragma value the way SQLite reports it back.
func pragmaOnOff(enabled bool) string {
	if enabled {
		return "ON"
	}
	return "OFF"
}

// pragmaWrite is the closed set of connection-local boolean PRAGMA writes this
// package performs. Value and pragma are one enum, and the statements live in
// zero-argument selector methods, because that is the only shape in which SQL
// text stays decidable from source for the architecture guard.
type pragmaWrite uint8

const (
	foreignKeysOn pragmaWrite = iota + 1
	foreignKeysOff
	ignoreCheckConstraintsOn
	ignoreCheckConstraintsOff
)

// foreignKeysWrite selects the write that restores a captured enforcement value.
func foreignKeysWrite(enabled bool) pragmaWrite {
	if enabled {
		return foreignKeysOn
	}
	return foreignKeysOff
}

// statement is the exact write this value performs.
func (write pragmaWrite) statement() string {
	switch write {
	case foreignKeysOn:
		return "PRAGMA foreign_keys=ON"
	case foreignKeysOff:
		return "PRAGMA foreign_keys=OFF"
	case ignoreCheckConstraintsOn:
		return "PRAGMA ignore_check_constraints=ON"
	case ignoreCheckConstraintsOff:
		return "PRAGMA ignore_check_constraints=OFF"
	default:
		panic("unknown pragma write")
	}
}

// readStatement is the read-back that proves the write landed.
func (write pragmaWrite) readStatement() string {
	switch write {
	case foreignKeysOn, foreignKeysOff:
		return "PRAGMA foreign_keys"
	case ignoreCheckConstraintsOn, ignoreCheckConstraintsOff:
		return "PRAGMA ignore_check_constraints"
	default:
		panic("unknown pragma write")
	}
}

// pragma names the pragma for diagnostics.
func (write pragmaWrite) pragma() string {
	switch write {
	case foreignKeysOn, foreignKeysOff:
		return "foreign_keys"
	case ignoreCheckConstraintsOn, ignoreCheckConstraintsOff:
		return "ignore_check_constraints"
	default:
		panic("unknown pragma write")
	}
}

// enabled is the value this write establishes, and therefore the value the
// read-back must report.
func (write pragmaWrite) enabled() bool {
	switch write {
	case foreignKeysOn, ignoreCheckConstraintsOn:
		return true
	case foreignKeysOff, ignoreCheckConstraintsOff:
		return false
	default:
		panic("unknown pragma write")
	}
}

// setPragmaVerified performs one connection-local boolean PRAGMA write and
// proves it landed by reading the value back.
//
// The read-back is the whole point. SQLite silently ignores PRAGMA foreign_keys
// while a transaction is open on the connection (see pauseForeignKeys): the Exec
// reports success and changes nothing. A restore that trusts that success hands
// the connection back to its pool carrying the enforcement state this package
// chose rather than the state its owner configured, and nothing ever notices. So
// every write of a pragma this package captures and restores is verified, and an
// unverifiable one is reported to the caller, whose fail-closed action is to
// retire the connection.
func setPragmaVerified(ctx context.Context, conn sqlQueryer, write pragmaWrite) error {
	value := pragmaOnOff(write.enabled())
	if _, err := conn.ExecContext(ctx, write.statement()); err != nil {
		return fmt.Errorf("set PRAGMA %s=%s: %w", write.pragma(), value, err)
	}
	var readBack int
	if err := conn.QueryRowContext(ctx, write.readStatement()).Scan(&readBack); err != nil {
		return fmt.Errorf(
			"read back PRAGMA %s after setting it to %s: %w; where: internal/sqlite, verified pragma write; "+
				"impact: the write cannot be proven, so the connection's state is unknown; fix: verify the "+
				"connection is still live and retry", write.pragma(), value, err)
	}
	if (readBack != 0) != write.enabled() {
		return fmt.Errorf(
			"set PRAGMA %s=%s: the connection still reports %s; why: SQLite ignores this pragma while a "+
				"transaction is open on the connection, so the statement succeeded without taking effect; "+
				"where: internal/sqlite, verified pragma write; impact: the connection's state is not the one "+
				"this package requires, so it must not be handed back to the pool; fix: close every transaction "+
				"on the connection before changing this pragma",
			write.pragma(), value, pragmaOnOff(readBack != 0))
	}
	return nil
}

// setBusyTimeoutVerified writes the connection-local busy timeout and proves the
// write landed, for the same reason setPragmaVerified does: an
// unverified restore can leave a borrowed connection carrying a contention
// budget its owner never chose.
func setBusyTimeoutVerified(ctx context.Context, conn sqlQueryer, milliseconds int64) error {
	if _, err := conn.ExecContext(ctx, fmt.Sprintf("PRAGMA busy_timeout=%d", milliseconds)); err != nil {
		return fmt.Errorf("set PRAGMA busy_timeout=%d: %w", milliseconds, err)
	}
	readBack, err := readBusyTimeoutPragma(ctx, conn)
	if err != nil {
		return err
	}
	if readBack != milliseconds {
		return fmt.Errorf(
			"set PRAGMA busy_timeout=%d: the connection still reports %dms; where: internal/sqlite, verified "+
				"pragma write; impact: the connection's contention budget is not the one requested, so it must "+
				"not be handed back to the pool; fix: verify nothing else is rewriting busy_timeout on this "+
				"connection and retry", milliseconds, readBack)
	}
	return nil
}

// armForeignKeys establishes this package's lease invariant — PRAGMA
// foreign_keys=ON for the whole lease — and decides what release owes the pool.
//
// Design decision (borrowed pools), recorded deliberately: the prior value is
// captured and restored rather than demanded pool-wide at OpenBorrowed. A
// verify-at-open alternative cannot actually be enforced: database/sql creates
// connections lazily and exposes no way to enumerate or pin the pool's
// connections, so a check at open would sample exactly one connection and assert
// nothing about the others — false assurance, while still silently rewriting the
// caller's configuration. Capture/restore is checkable on every connection this
// package ever touches, and it keeps OpenBorrowed's documented contract that the
// caller retains pool-configuration ownership: whatever the caller configured
// (including foreign_keys OFF, and therefore whether ON DELETE CASCADE fires for
// the caller's own statements) is what the caller gets back, on every connection
// alike. Callers that need cascade must configure their own pool for it; this
// package never makes that choice on their behalf, and never leaves half the
// pool disagreeing with the other half.
func (scope *connScope) armForeignKeys(discipline foreignKeyDiscipline) error {
	switch discipline {
	case foreignKeysPoolOwned:
		// Self-healing. The owned pool's DSN already carries foreign_keys(1), but a
		// lease that toggled enforcement OFF for a table rebuild and then failed to
		// restore it would otherwise leave that one pooled connection unenforced for
		// the rest of the process, making integrity depend on which connection an
		// operation happened to draw. Re-arming here bounds that drift to a single
		// lease. Nothing is restored on release: ON is this pool's invariant.
		if _, err := scope.conn.ExecContext(scope.ctx, "PRAGMA foreign_keys=ON"); err != nil {
			return fmt.Errorf(
				"sqlite: enable foreign-key enforcement on the leased connection: %w; "+
					"where: internal/sqlite, connection lease; impact: the operation is refused rather than run "+
					"with foreign keys unenforced; fix: retry with a live context, or reopen the database", err)
		}
		return nil
	case foreignKeysPoolBorrowed:
		enabled, err := readForeignKeysPragma(scope.ctx, scope.conn)
		if err != nil {
			return err
		}
		if enabled {
			return nil
		}
		if _, err := scope.conn.ExecContext(scope.ctx, "PRAGMA foreign_keys=ON"); err != nil {
			return fmt.Errorf(
				"sqlite: enable foreign-key enforcement on the borrowed connection: %w; "+
					"where: internal/sqlite, borrowed-pool connection lease; impact: the operation is refused "+
					"rather than run with foreign keys unenforced; fix: retry with a live context, or verify the "+
					"borrowed pool is still open", err)
		}
		scope.restoreForeignKeysOff = true
		return nil
	default:
		panic("unknown foreign key discipline")
	}
}

// restoreBorrowedPragmas hands a borrowed connection back to its owner's pool
// with exactly the connection-local PRAGMA state it arrived with. If the restore
// cannot be proven, the connection is retired instead of returned, so the caller
// can never draw a connection this package silently reconfigured.
func (scope *connScope) restoreBorrowedPragmas() error {
	if scope == nil || scope.conn == nil || scope.discarded || !scope.restoreForeignKeysOff {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), pragmaControlTimeout)
	defer cancel()
	// Verified, not fire-and-forget: if this lease is released while a transaction
	// is open on the connection, the restore statement succeeds and does nothing,
	// and the caller would get a connection back with Provenance's enforcement
	// still on. The read-back is what turns that silent hole into a retirement.
	if err := setPragmaVerified(ctx, scope.conn, foreignKeysOff); err != nil {
		scope.markBad()
		return fmt.Errorf("restore borrowed connection foreign-key state: %w; connection retired; registration may have committed; inspect the store before retrying", err)
	}
	scope.restoreForeignKeysOff = false
	return nil
}

// pauseForeignKeys turns connection-local foreign-key enforcement off for a
// table rebuild or an adversarial fixture that must move rows past their
// constraints, and returns the restore. PRAGMA foreign_keys is a no-op inside a
// transaction, so it brackets the transaction instead of living in it.
//
// The restore takes the operation's own error and returns the error the caller
// should return, so a failed restore is never dropped on an already-failed path.
// A connection whose enforcement cannot be proven restored is retired rather than
// returned to the pool; on top of that, every lease re-arms enforcement at bind
// (see armForeignKeys), so drift cannot outlive one lease either way.
//
// Usage requires a named error return:
//
//	restoreFK, err := scope.pauseForeignKeys("Caller")
//	if err != nil {
//		return err
//	}
//	defer func() { err = restoreFK(err) }()
func (scope *connScope) pauseForeignKeys(what string) (func(error) error, error) {
	if _, err := scope.conn.ExecContext(scope.ctx, "PRAGMA foreign_keys=OFF"); err != nil {
		return nil, fmt.Errorf(
			"%s: disable foreign-key enforcement on the pinned connection: %w; "+
				"where: internal/sqlite, before the bracketing transaction; impact: nothing ran and nothing "+
				"was written; fix: retry with a live context on an open database", what, err)
	}
	return func(operationErr error) error {
		// The caller's context may already be canceled or expired; restoring this
		// connection's enforcement is not the caller's operation, so it is bounded
		// on its own.
		ctx, cancel := context.WithTimeout(context.Background(), pragmaControlTimeout)
		defer cancel()
		if err := setPragmaVerified(ctx, scope.conn, foreignKeysOn); err != nil {
			scope.markBad()
			return errors.Join(operationErr, fmt.Errorf(
				"%s: restore foreign-key enforcement on the pinned connection: %w; "+
					"where: internal/sqlite, after the bracketing transaction; impact: the connection was "+
					"retired instead of returned to the pool, so no later operation runs unenforced; "+
					"fix: verify the database is still open and retry the operation", what, err))
		}
		return operationErr
	}, nil
}

// suppressCheckConstraints turns connection-local CHECK enforcement off for an
// adversarial fixture that must land a row past a structural CHECK so a
// production reducer-level guard is what catches it, and returns the restore.
//
// Same shape and same reasoning as pauseForeignKeys: the restore takes the
// operation's own error and returns the error the caller should return, the
// restore is proven by read-back, and a connection whose enforcement cannot be
// proven restored is retired rather than returned to the pool. A fixture that
// left CHECK enforcement off on a pooled connection would silently disarm the
// schema for every later operation that drew it.
//
// Usage requires a named error return:
//
//	restoreChecks, err := scope.suppressCheckConstraints("Caller")
//	if err != nil {
//		return err
//	}
//	defer func() { err = restoreChecks(err) }()
func (scope *connScope) suppressCheckConstraints(what string) (func(error) error, error) {
	if err := setPragmaVerified(scope.ctx, scope.conn, ignoreCheckConstraintsOn); err != nil {
		return nil, fmt.Errorf(
			"%s: disable CHECK enforcement on the pinned connection: %w; "+
				"where: internal/sqlite, before the bracketing transaction; impact: nothing ran and nothing "+
				"was written; fix: retry with a live context on an open database", what, err)
	}
	return func(operationErr error) error {
		// The caller's context may already be canceled or expired; restoring this
		// connection's enforcement is not the caller's operation, so it is bounded
		// on its own.
		ctx, cancel := context.WithTimeout(context.Background(), pragmaControlTimeout)
		defer cancel()
		if err := setPragmaVerified(ctx, scope.conn, ignoreCheckConstraintsOff); err != nil {
			scope.markBad()
			return errors.Join(operationErr, fmt.Errorf(
				"%s: restore CHECK enforcement on the pinned connection: %w; "+
					"where: internal/sqlite, after the bracketing transaction; impact: the connection was "+
					"retired instead of returned to the pool, so no later operation runs with CHECK "+
					"constraints disabled; fix: verify the database is still open and retry the operation",
				what, err))
		}
		return operationErr
	}, nil
}

// captureBorrowedActivationPragmas snapshots the two connection-local pragmas
// activation rewrites (busy_timeout and foreign_keys) on a borrowed connection
// and returns the restore for the caller to run before handing the connection
// back. The restore reports its own failure: unlike a per-operation lease, an
// activation failure that also loses the caller's pool configuration is exactly
// the condition the caller must be told about.
func captureBorrowedActivationPragmas(scope *connScope) (func() error, error) {
	ctx := scope.ctx
	foreignKeys, err := readForeignKeysPragma(ctx, scope.conn)
	if err != nil {
		return nil, err
	}
	busyTimeoutMS, err := readBusyTimeoutPragma(ctx, scope.conn)
	if err != nil {
		return nil, fmt.Errorf(
			"sqlite.OpenBorrowed: %w; where: internal/sqlite.OpenBorrowed, schema activation; impact: "+
				"activation is refused because the caller's pool configuration could not be preserved; "+
				"fix: verify the borrowed pool is live and retry OpenBorrowed", err)
	}
	foreignKeysValue := "OFF"
	if foreignKeys {
		foreignKeysValue = "ON"
	}
	return func() error {
		if scope.discarded {
			return errors.New("sqlite.OpenBorrowedContext: activation connection retired after uncertain transaction cleanup; no connection returned to pool; fix: inspect store state before retrying")
		}
		restoreCtx := scope.cleanupContext()
		var restoreErr error
		// Both restores are proven by read-back: an activation that left a
		// transaction open on this connection would otherwise make the foreign_keys
		// statement a silent no-op and hand the caller a connection Provenance
		// reconfigured.
		if err := setBusyTimeoutVerified(restoreCtx, scope.conn, busyTimeoutMS); err != nil {
			restoreErr = errors.Join(restoreErr, fmt.Errorf("restore borrowed busy_timeout to %dms: %w", busyTimeoutMS, err))
		}
		if err := setPragmaVerified(restoreCtx, scope.conn, foreignKeysWrite(foreignKeys)); err != nil {
			restoreErr = errors.Join(restoreErr, fmt.Errorf("restore borrowed foreign_keys to %s: %w", foreignKeysValue, err))
		}
		if restoreErr == nil {
			return nil
		}
		// Fail closed: the connection is retired rather than returned with a pragma
		// state this package cannot prove.
		scope.markBad()
		return fmt.Errorf(
			"sqlite.OpenBorrowed: %w; where: internal/sqlite.OpenBorrowed, returning the activation connection; "+
				"impact: the borrowed connection was retired instead of returned to your pool, and this open "+
				"failed; fix: verify the borrowed pool is healthy and retry OpenBorrowed", restoreErr)
	}, nil
}

func (scope *connScope) applyActivationPragmas(busyTimeout time.Duration) error {
	busyTimeoutMilliseconds := busyTimeout.Milliseconds()
	if busyTimeoutMilliseconds < 0 {
		busyTimeoutMilliseconds = 0
	}
	if _, err := scope.conn.ExecContext(scope.ctx, fmt.Sprintf("PRAGMA busy_timeout=%d", busyTimeoutMilliseconds)); err != nil {
		return fmt.Errorf("set activation busy timeout: %w", err)
	}
	if _, err := scope.conn.ExecContext(scope.ctx, "PRAGMA foreign_keys=OFF"); err != nil {
		return fmt.Errorf("disable foreign key enforcement for activation: %w", err)
	}
	return nil
}

func (scope *connScope) enableForeignKeys() error {
	if _, err := scope.conn.ExecContext(scope.ctx, "PRAGMA foreign_keys=ON"); err != nil {
		return fmt.Errorf("enable foreign key enforcement after activation: %w", err)
	}
	return nil
}

func (scope *connScope) enableWAL() error {
	var mode string
	if err := scope.conn.QueryRowContext(scope.ctx, "PRAGMA journal_mode=WAL").Scan(&mode); err != nil {
		return fmt.Errorf("set WAL journal mode: %w", err)
	}
	if !strings.EqualFold(mode, "wal") {
		return fmt.Errorf("set WAL journal mode: SQLite returned %q, want wal", mode)
	}
	return nil
}

func (scope *connScope) setSynchronousNormal() error {
	if _, err := scope.conn.ExecContext(scope.ctx, "PRAGMA synchronous=NORMAL"); err != nil {
		return fmt.Errorf("set synchronous=NORMAL: %w", err)
	}
	return nil
}

// Schema DDL -----------------------------------------------------------------

const (
	providersDDL = "CREATE TABLE IF NOT EXISTS providers (id INTEGER PRIMARY KEY, name TEXT NOT NULL UNIQUE) STRICT"
	mlModelsDDL  = `CREATE TABLE IF NOT EXISTS ml_models (
			id INTEGER PRIMARY KEY, provider_id INTEGER NOT NULL REFERENCES providers(id), name TEXT NOT NULL,
			UNIQUE (provider_id, name)) STRICT`
	agentsDDL   = "CREATE TABLE IF NOT EXISTS agents (id TEXT PRIMARY KEY, kind_id INTEGER NOT NULL REFERENCES agent_kinds(id)) STRICT"
	agentsMLDDL = "CREATE TABLE IF NOT EXISTS agents_ml (agent_id TEXT PRIMARY KEY REFERENCES agents(id), role_id INTEGER NOT NULL REFERENCES roles(id), model_id INTEGER NOT NULL REFERENCES ml_models(id)) STRICT, WITHOUT ROWID"
)

func (scope *connScope) ensureSchema(models []ptypes.ModelEntry) error {
	ddl := []string{
		"CREATE TABLE IF NOT EXISTS statuses (id INTEGER PRIMARY KEY, name TEXT NOT NULL UNIQUE) STRICT",
		"CREATE TABLE IF NOT EXISTS priorities (id INTEGER PRIMARY KEY, name TEXT NOT NULL UNIQUE) STRICT",
		"CREATE TABLE IF NOT EXISTS task_types (id INTEGER PRIMARY KEY, name TEXT NOT NULL UNIQUE) STRICT",
		"CREATE TABLE IF NOT EXISTS edge_kinds (id INTEGER PRIMARY KEY, name TEXT NOT NULL UNIQUE) STRICT",
		"CREATE TABLE IF NOT EXISTS agent_kinds (id INTEGER PRIMARY KEY, name TEXT NOT NULL UNIQUE) STRICT",
		providersDDL,
		"CREATE TABLE IF NOT EXISTS roles (id INTEGER PRIMARY KEY, name TEXT NOT NULL UNIQUE) STRICT",
		"CREATE TABLE IF NOT EXISTS phases (id INTEGER PRIMARY KEY, name TEXT NOT NULL UNIQUE) STRICT",
		"CREATE TABLE IF NOT EXISTS stages (id INTEGER PRIMARY KEY, name TEXT NOT NULL UNIQUE) STRICT",
		mlModelsDDL,
		agentsDDL,
		"CREATE TABLE IF NOT EXISTS agents_human (agent_id TEXT PRIMARY KEY REFERENCES agents(id), name TEXT NOT NULL, contact TEXT NOT NULL DEFAULT '') STRICT, WITHOUT ROWID",
		agentsMLDDL,
		"CREATE TABLE IF NOT EXISTS agents_software (agent_id TEXT PRIMARY KEY REFERENCES agents(id), name TEXT NOT NULL, version TEXT NOT NULL DEFAULT '', source TEXT NOT NULL DEFAULT '') STRICT, WITHOUT ROWID",
		`CREATE TABLE IF NOT EXISTS tasks (
			id TEXT PRIMARY KEY, namespace TEXT NOT NULL, title TEXT NOT NULL,
			description TEXT NOT NULL DEFAULT '', status_id INTEGER NOT NULL DEFAULT 0 REFERENCES statuses(id),
			priority_id INTEGER NOT NULL DEFAULT 2 REFERENCES priorities(id), type_id INTEGER NOT NULL DEFAULT 2 REFERENCES task_types(id),
			phase_id INTEGER NOT NULL REFERENCES phases(id), owner_id TEXT REFERENCES agents(id), notes TEXT NOT NULL DEFAULT '',
			created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL, closed_at INTEGER, close_reason TEXT NOT NULL DEFAULT '',
			last_journal_id INTEGER NOT NULL REFERENCES journal(journal_id)) STRICT`,
		"CREATE INDEX IF NOT EXISTS idx_tasks_namespace ON tasks (namespace)",
		"CREATE INDEX IF NOT EXISTS idx_tasks_status ON tasks (status_id)",
		"CREATE INDEX IF NOT EXISTS idx_tasks_priority ON tasks (priority_id)",
		"CREATE INDEX IF NOT EXISTS idx_tasks_type ON tasks (type_id)",
		"CREATE INDEX IF NOT EXISTS idx_tasks_phase ON tasks (phase_id)",
		"CREATE INDEX IF NOT EXISTS idx_tasks_owner ON tasks (owner_id)",
		"CREATE TABLE IF NOT EXISTS edges (source_id TEXT NOT NULL REFERENCES tasks(id), target_id TEXT NOT NULL, kind_id INTEGER NOT NULL REFERENCES edge_kinds(id), created_at INTEGER NOT NULL, PRIMARY KEY (source_id, target_id, kind_id)) STRICT, WITHOUT ROWID",
		"CREATE INDEX IF NOT EXISTS idx_edges_source ON edges (source_id)",
		"CREATE INDEX IF NOT EXISTS idx_edges_target ON edges (target_id)",
		"CREATE INDEX IF NOT EXISTS idx_edges_kind ON edges (kind_id)",
		"CREATE TABLE IF NOT EXISTS activities (id TEXT PRIMARY KEY, agent_id TEXT NOT NULL REFERENCES agents(id), phase_id INTEGER NOT NULL REFERENCES phases(id), stage_id INTEGER NOT NULL REFERENCES stages(id), started_at INTEGER NOT NULL, ended_at INTEGER, notes TEXT NOT NULL DEFAULT '') STRICT",
		"CREATE INDEX IF NOT EXISTS idx_activities_agent ON activities (agent_id)",
		"CREATE INDEX IF NOT EXISTS idx_activities_phase ON activities (phase_id)",
		"CREATE TABLE IF NOT EXISTS labels (task_id TEXT NOT NULL REFERENCES tasks(id), name TEXT NOT NULL, PRIMARY KEY (task_id, name)) STRICT, WITHOUT ROWID",
		"CREATE INDEX IF NOT EXISTS idx_labels_name ON labels (name)",
		"CREATE TABLE IF NOT EXISTS comments (id TEXT PRIMARY KEY, task_id TEXT NOT NULL REFERENCES tasks(id), author_id TEXT NOT NULL REFERENCES agents(id), body TEXT NOT NULL, created_at INTEGER NOT NULL) STRICT",
		"CREATE INDEX IF NOT EXISTS idx_comments_task ON comments (task_id)",
		"CREATE INDEX IF NOT EXISTS idx_comments_author ON comments (author_id)",
	}
	for _, statement := range ddl {
		if _, err := scope.conn.ExecContext(scope.ctx, statement); err != nil {
			return fmt.Errorf("ensureSchema: statement %q: %w", statement, err)
		}
	}
	if err := scope.seedReferenceData(models); err != nil {
		return err
	}
	if err := scope.ensureJournalSchema(); err != nil {
		return err
	}
	if err := scope.ensureOperationsSchema(); err != nil {
		return err
	}
	if err := scope.ensureAssignmentFence(); err != nil {
		return err
	}
	// Last, after every table rebuild above: the verified-as-of ledger and its
	// per-table change triggers. Creating them here means a rebuild that dropped a
	// covered table has already finished, so coverage is complete when this
	// returns.
	return scope.ensureVerifiedLedgerSchema()
}

// Seed data ------------------------------------------------------------------

// referenceSeeds is the closed reference-data seed set activation writes with
// INSERT OR IGNORE. It is package-level so the currency probe can verify every
// seeded row already exists before activation is allowed to skip; the seeder and
// the probe share one definition rather than two that could drift.
var referenceSeeds = []struct {
	kind  referenceSeedKind
	names []string
}{
	{seedStatuses, []string{"open", "in_progress", "closed"}},
	{seedPriorities, []string{"critical", "high", "medium", "low", "backlog"}},
	{seedTaskTypes, []string{"bug", "feature", "task", "epic", "chore"}},
	{seedEdgeKinds, []string{"blocked_by", "derived_from", "supersedes", "discovered_from", "generated_by", "attributed_to"}},
	{seedAgentKinds, []string{"human", "machine_learning", "software"}},
	{seedProviders, []string{"anthropic", "google", "openai", "local"}},
	{seedRoles, []string{"human", "architect", "supervisor", "worker", "reviewer"}},
	{seedPhases, []string{"request", "elicit", "propose", "review", "plan_uat", "ratify", "handoff", "impl_plan", "worker_slices", "code_review", "impl_uat", "landing", "unscoped"}},
	{seedStages, []string{"not_started", "in_progress", "blocked", "complete"}},
}

func (scope *connScope) seedReferenceData(models []ptypes.ModelEntry) error {
	// Each lookup's statement is prepared once and reused across its rows, for
	// the same reason as the model registry below: the rows are few but the
	// parse is not, and this seeds nine lookups on every activation.
	for _, seed := range referenceSeeds {
		if err := scope.seedReferenceKind(seed.kind, seed.names); err != nil {
			return err
		}
	}
	if err := scope.seedMLModels(models); err != nil {
		return fmt.Errorf("seedReferenceData: %w", err)
	}
	return nil
}

// seedReferenceKind inserts one closed lookup's rows through a single prepared
// statement. The ids are the enum values the Go side uses, so the SQL lookup and
// the Go enum cannot drift.
func (scope *connScope) seedReferenceKind(kind referenceSeedKind, names []string) (err error) {
	insert, err := scope.conn.PrepareContext(scope.ctx, kind.query())
	if err != nil {
		return fmt.Errorf("seedReferenceData: prepare kind %d: %w", kind, err)
	}
	defer func() {
		if closeErr := insert.Close(); closeErr != nil && err == nil {
			err = fmt.Errorf("seedReferenceData: close prepared insert for kind %d: %w", kind, closeErr)
		}
	}()
	for id, name := range names {
		if _, err := insert.ExecContext(scope.ctx, id, name); err != nil {
			return fmt.Errorf("seedReferenceData: kind %d id %d: %w", kind, id, err)
		}
	}
	return nil
}

type referenceSeedKind uint8

const (
	seedStatuses referenceSeedKind = iota + 1
	seedPriorities
	seedTaskTypes
	seedEdgeKinds
	seedAgentKinds
	seedProviders
	seedRoles
	seedPhases
	seedStages
)

func (kind referenceSeedKind) query() string {
	switch kind {
	case seedStatuses:
		return "INSERT OR IGNORE INTO statuses (id,name) VALUES (?1,?2)"
	case seedPriorities:
		return "INSERT OR IGNORE INTO priorities (id,name) VALUES (?1,?2)"
	case seedTaskTypes:
		return "INSERT OR IGNORE INTO task_types (id,name) VALUES (?1,?2)"
	case seedEdgeKinds:
		return "INSERT OR IGNORE INTO edge_kinds (id,name) VALUES (?1,?2)"
	case seedAgentKinds:
		return "INSERT OR IGNORE INTO agent_kinds (id,name) VALUES (?1,?2)"
	case seedProviders:
		return "INSERT OR IGNORE INTO providers (id,name) VALUES (?1,?2)"
	case seedRoles:
		return "INSERT OR IGNORE INTO roles (id,name) VALUES (?1,?2)"
	case seedPhases:
		return "INSERT OR IGNORE INTO phases (id,name) VALUES (?1,?2)"
	case seedStages:
		return "INSERT OR IGNORE INTO stages (id,name) VALUES (?1,?2)"
	default:
		panic("unknown reference seed kind")
	}
}

// selectQuery returns the read-only form of one lookup's rows for the currency
// probe. Like query, it is a compile-time constant per kind.
func (kind referenceSeedKind) selectQuery() string {
	switch kind {
	case seedStatuses:
		return "SELECT id, name FROM statuses"
	case seedPriorities:
		return "SELECT id, name FROM priorities"
	case seedTaskTypes:
		return "SELECT id, name FROM task_types"
	case seedEdgeKinds:
		return "SELECT id, name FROM edge_kinds"
	case seedAgentKinds:
		return "SELECT id, name FROM agent_kinds"
	case seedProviders:
		return "SELECT id, name FROM providers"
	case seedRoles:
		return "SELECT id, name FROM roles"
	case seedPhases:
		return "SELECT id, name FROM phases"
	case seedStages:
		return "SELECT id, name FROM stages"
	default:
		panic("unknown reference seed kind")
	}
}

// insertMLModelSQL seeds one model row, resolving its provider by name so the
// caller never supplies a provider surrogate key.
const insertMLModelSQL = "INSERT OR IGNORE INTO ml_models (provider_id, name) VALUES (?1, ?2)"

// seedMLModels adds missing registry identities inside the activation transaction.
// Extra catalog rows and all existing surrogate IDs are retained. One projection
// and reused prepared inserts avoid per-model lookup queries or SQL compilation.
func (scope *connScope) seedMLModels(models []ptypes.ModelEntry) (err error) {
	projection, err := scope.modelSeedProjection()
	if err != nil {
		return err
	}
	if projection.contains(models) {
		return nil
	}
	providerInsert, err := scope.conn.PrepareContext(scope.ctx, "INSERT INTO providers (name) VALUES (?1) RETURNING id")
	if err != nil {
		return fmt.Errorf("seedMLModels: prepare missing provider insert: %w", err)
	}
	defer func() {
		if closeErr := providerInsert.Close(); closeErr != nil && err == nil {
			err = fmt.Errorf("seedMLModels: close prepared provider insert: %w", closeErr)
		}
	}()
	insert, err := scope.conn.PrepareContext(scope.ctx, insertMLModelSQL)
	if err != nil {
		return fmt.Errorf("seedMLModels: prepare model insert: %w", err)
	}
	// A leaked prepared statement holds a compiled SQLite statement on the
	// activation connection, so the close is reported rather than dropped.
	defer func() {
		if closeErr := insert.Close(); closeErr != nil && err == nil {
			err = fmt.Errorf("seedMLModels: close prepared model insert: %w", closeErr)
		}
	}()
	for _, model := range models {
		key := modelSeedKey{model.Provider, model.Name}
		if _, present := projection.models[key]; present {
			continue
		}
		providerID, known := projection.providers[model.Provider]
		if !known {
			if err := providerInsert.QueryRowContext(scope.ctx, string(model.Provider)).Scan(&providerID); err != nil {
				return fmt.Errorf("seedMLModels: insert missing provider %q during registry reconciliation: %w", model.Provider, err)
			}
			projection.providers[model.Provider] = providerID
		}
		if _, err := insert.ExecContext(scope.ctx, providerID, string(model.Name)); err != nil {
			return fmt.Errorf("seedMLModels: insert (%s, %q): %w", model.Provider.String(), model.Name, err)
		}
		projection.models[key] = struct{}{}
	}
	return nil
}

type modelSeedKey struct {
	provider ptypes.Provider
	model    ptypes.ModelID
}

type modelSeedProjection struct {
	providers map[ptypes.Provider]int64
	models    map[modelSeedKey]struct{}
}

func (projection modelSeedProjection) contains(models []ptypes.ModelEntry) bool {
	for _, model := range models {
		if _, present := projection.models[modelSeedKey{model.Provider, model.Name}]; !present {
			return false
		}
	}
	return true
}

// A left join retains providers with no models. Both seeding and the read-only
// currency probe use this exact identity set, never a catalog-size heuristic.
func (scope *connScope) modelSeedProjection() (modelSeedProjection, error) {
	projection := modelSeedProjection{
		providers: make(map[ptypes.Provider]int64),
		models:    make(map[modelSeedKey]struct{}),
	}
	if err := scope.queryRows("SELECT p.id, p.name, m.name FROM providers p LEFT JOIN ml_models m ON m.provider_id = p.id", nil, func(rows *sql.Rows) error {
		var id int64
		var name string
		var model sql.NullString
		if err := rows.Scan(&id, &name, &model); err != nil {
			return err
		}
		provider := ptypes.Provider(name)
		projection.providers[provider] = id
		if model.Valid {
			projection.models[modelSeedKey{provider, ptypes.ModelID(model.String)}] = struct{}{}
		}
		return nil
	}); err != nil {
		return modelSeedProjection{}, fmt.Errorf("modelSeedProjection: read provider/model identities during activation: %w", err)
	}
	return projection, nil
}

// Scan helpers ---------------------------------------------------------------

// ScanTask converts the documented 14-column task selection into a ptypes.Task.
func ScanTask(row sqlRowScanner) (ptypes.Task, error) {
	var (
		idText, ignoredNamespace, title, description, notes, closeReason string
		status, priority, taskType, phase                                int
		owner                                                            sql.NullString
		createdAt, updatedAt                                             int64
		closedAt                                                         sql.NullInt64
	)
	if err := row.Scan(&idText, &ignoredNamespace, &title, &description, &status, &priority, &taskType, &phase, &owner, &notes, &createdAt, &updatedAt, &closedAt, &closeReason); err != nil {
		return ptypes.Task{}, fmt.Errorf("scan task row: %w", err)
	}
	id, err := ptypes.ParseTaskID(idText)
	if err != nil {
		return ptypes.Task{}, fmt.Errorf("scanTask: invalid task ID %q: %w", idText, err)
	}
	var ownerID *ptypes.AgentID
	if owner.Valid {
		parsed, err := ptypes.ParseAgentID(owner.String)
		if err != nil {
			return ptypes.Task{}, fmt.Errorf("scanTask: invalid owner_id %q: %w", owner.String, err)
		}
		ownerID = &parsed
	}
	var closed *time.Time
	if closedAt.Valid {
		value := time.Unix(0, closedAt.Int64).UTC()
		closed = &value
	}
	return ptypes.Task{
		ID: id, Title: title, Description: description, Status: ptypes.Status(status),
		Priority: ptypes.Priority(priority), Type: ptypes.TaskType(taskType), Phase: ptypes.Phase(phase),
		Owner: ownerID, Notes: notes, CreatedAt: time.Unix(0, createdAt).UTC(),
		UpdatedAt: time.Unix(0, updatedAt).UTC(), ClosedAt: closed, CloseReason: closeReason,
	}, nil
}

func ScanActivity(row sqlRowScanner) (ptypes.Activity, error) {
	var idText, agentText, notes string
	var phase, stage int
	var startedAt int64
	var endedAt sql.NullInt64
	if err := row.Scan(&idText, &agentText, &phase, &stage, &startedAt, &endedAt, &notes); err != nil {
		return ptypes.Activity{}, fmt.Errorf("scan activity row: %w", err)
	}
	id, err := ptypes.ParseActivityID(idText)
	if err != nil {
		return ptypes.Activity{}, fmt.Errorf("scanActivity: invalid activity ID %q: %w", idText, err)
	}
	agentID, err := ptypes.ParseAgentID(agentText)
	if err != nil {
		return ptypes.Activity{}, fmt.Errorf("scanActivity: invalid agent_id %q: %w", agentText, err)
	}
	var ended *time.Time
	if endedAt.Valid {
		value := time.Unix(0, endedAt.Int64).UTC()
		ended = &value
	}
	return ptypes.Activity{ID: id, AgentID: agentID, Phase: ptypes.Phase(phase), Stage: ptypes.Stage(stage), StartedAt: time.Unix(0, startedAt).UTC(), EndedAt: ended, Notes: notes}, nil
}

func ScanComment(row sqlRowScanner) (ptypes.Comment, error) {
	var idText, taskText, authorText, body string
	var createdAt int64
	if err := row.Scan(&idText, &taskText, &authorText, &body, &createdAt); err != nil {
		return ptypes.Comment{}, fmt.Errorf("scan comment row: %w", err)
	}
	id, err := ptypes.ParseCommentID(idText)
	if err != nil {
		return ptypes.Comment{}, fmt.Errorf("scanComment: invalid comment ID %q: %w", idText, err)
	}
	taskID, err := ptypes.ParseTaskID(taskText)
	if err != nil {
		return ptypes.Comment{}, fmt.Errorf("scanComment: invalid task_id %q: %w", taskText, err)
	}
	authorID, err := ptypes.ParseAgentID(authorText)
	if err != nil {
		return ptypes.Comment{}, fmt.Errorf("scanComment: invalid author_id %q: %w", authorText, err)
	}
	return ptypes.Comment{ID: id, TaskID: taskID, AuthorID: authorID, Body: body, CreatedAt: time.Unix(0, createdAt).UTC()}, nil
}

func TimeToNullInt(value *time.Time) any {
	if value == nil {
		return nil
	}
	return value.UnixNano()
}

// Startup preflight ----------------------------------------------------------

func preflightExistingReadOnly(target openTarget, models []ptypes.ModelEntry, observer func(replayObservation)) (bool, error) {
	readOnlyDSN := target.readOnlyDSN
	if _, err := os.Stat(target.path + "-wal"); os.IsNotExist(err) {
		readOnlyDSN, err = withSQLiteQuery(readOnlyDSN, map[string]string{"immutable": "1"}, nil)
		if err != nil {
			return false, err
		}
	} else if err != nil {
		return false, fmt.Errorf("inspect WAL sidecar before read-only preflight: %w", err)
	}
	readOnly, err := openConfiguredSQLDB(readOnlyDSN, 1)
	if err != nil {
		return false, err
	}
	defer readOnly.Close()
	conn, err := readOnly.Conn(context.Background())
	if err != nil {
		return false, err
	}
	defer conn.Close()
	preflight := borrowConnScope(conn, projectionTargetLive)
	preflight.replayObserver = observer
	preflight.replayCaller = "read_only_preflight"
	if err := requireCurrentIDFormat(preflight.ctx, conn, target.display); err != nil {
		return false, err
	}
	existing, err := preflight.tableExists("journal")
	if err != nil {
		return existing, err
	}
	// ledgerCurrent records that the durable verified-as-of ledger still describes
	// this store, which is what lets the whole-store integrity and replay checks
	// below (and the isolated activation clone that re-runs them on a copy) be
	// skipped. It is set only after the structural checks that precede it pass, and
	// a read error leaves it false: the slow path is always the safe default.
	ledgerCurrent := false
	if existing {
		contextSchema, err := preflight.classifyFactContextSchema()
		if err != nil {
			return true, err
		}
		if err := preflight.preflightCanonicalColumnsReadOnly(); err != nil {
			return true, err
		}
		if contextSchema != factContextSchemaLegacy {
			// The journal-spine shape preflight is reachable today through
			// replayProjections below; run it first so the ledger skip cannot be
			// taken over a spine whose column set moved out of band.
			if err := preflight.preflightSchema(); err != nil {
				return true, err
			}
			if current, err := preflight.verifiedLedgerCurrent(); err == nil {
				ledgerCurrent = current
			}
			if !ledgerCurrent {
				// A current v3 ledger predates the per-table vector. Activation
				// creates the vector tables and adopts that proof in place, so the
				// preflight can skip the whole-store checks and the clone. If
				// adoption fails inside activation, activation still runs the full
				// path there.
				if adoptable, err := preflight.adoptableVerifiedLedger(); err == nil && adoptable {
					ledgerCurrent = true
				}
			}
			if !ledgerCurrent {
				// A stale ledger whose journal tail is unchanged and whose moved
				// tables all have table-local coverage is verified by the same
				// partial checks activation will repeat and persist. Running the
				// read-only checks here keeps the preflight's clone skip; a
				// concurrent write, a torn vector, or any journal/projection change
				// still falls through to the whole-store path below.
				if before, err := preflight.readVerifiedStoreIdentity(); err == nil && preflight.verifiedPrefixVersionCurrent() {
					if _, eligible := preflight.partialLedgerEligible(before, models); eligible {
						ledgerCurrent = true
					}
				}
			}
			// A current ledger alone does not prove the schema is one activation
			// would accept: the isolated clone below stays the gate for a schema
			// whose object names collide, so the clone may be skipped only for a
			// schema that is exactly this build's object set. The adoption branch
			// above is the one exception: a v3 store is missing the ledger's own
			// vector tables, and activation creates them before adopting.
			if ledgerCurrent {
				if pristine, err := preflight.activationSchemaIsPristine(); err != nil || !pristine {
					ledgerCurrent = false
				}
			}
		}
		if !ledgerCurrent {
			if contextSchema == factContextSchemaLegacy {
				if err := preflight.verifyIntegrityReadOnlyLegacyCompatible(); err != nil {
					return true, err
				}
				if _, err := preflight.replayProjectionsVerifiedFactContexts(true); err != nil {
					return true, err
				}
			} else {
				// A stale ledger may still carry a verified journal prefix; the
				// read-only verification then validates only the rows above it.
				releasePrefix := preflight.trustVerifiedPrefix()
				defer releasePrefix()
				if err := preflight.verifyIntegrity(); err != nil {
					return true, err
				}
				if _, err := preflight.replayProjectionsVerifiedFactContexts(false); err != nil {
					return true, err
				}
				releasePrefix()
			}
		}
	}
	// The isolated activation clone exists to prove activation would accept this
	// store without writing it: it copies the database and runs activation on the
	// copy. A current verified-as-of ledger proves the same thing more cheaply —
	// this store is already what activation produces, nothing covered has moved
	// since both checks passed, and activation would write nothing — so the copy
	// is skipped. Any store that is not provably current still takes it.
	if !ledgerCurrent {
		if err := preflightActivationClone(conn, models); err != nil {
			return existing, err
		}
	}
	return existing, nil
}

type moderncBackuper interface {
	NewBackup(string) (*moderncsqlite.Backup, error)
}

func preflightActivationClone(source *sql.Conn, models []ptypes.ModelEntry) error {
	n := memoryDBCounter.Add(1)
	cloneURI := fmt.Sprintf("file:provenance-preflight-%d?mode=memory&cache=shared", n)
	cloneDSN, err := withSQLiteQuery(cloneURI, nil, []string{fmt.Sprintf("busy_timeout(%d)", busyTimeoutMS)})
	if err != nil {
		return err
	}
	cloneDB, err := openConfiguredSQLDB(cloneDSN, 1)
	if err != nil {
		return fmt.Errorf("open isolated activation clone: %w", err)
	}
	defer cloneDB.Close()
	cloneConn, err := cloneDB.Conn(context.Background())
	if err != nil {
		return fmt.Errorf("lease isolated activation clone: %w", err)
	}
	defer cloneConn.Close()

	if err := source.Raw(func(driverConn any) error {
		backuper, ok := driverConn.(moderncBackuper)
		if !ok {
			return errors.New("modernc driver connection does not expose NewBackup; cannot perform read-only activation clone")
		}
		backup, err := backuper.NewBackup(cloneURI)
		if err != nil {
			return fmt.Errorf("start read-only activation clone: %w", err)
		}
		_, stepErr := backup.Step(-1)
		finishErr := backup.Finish()
		if stepErr != nil {
			if finishErr != nil {
				return errors.Join(fmt.Errorf("copy read-only activation clone: %w", stepErr), fmt.Errorf("finish read-only activation clone: %w", finishErr))
			}
			return fmt.Errorf("copy read-only activation clone: %w", stepErr)
		}
		if finishErr != nil {
			return fmt.Errorf("finish read-only activation clone: %w", finishErr)
		}
		return nil
	}); err != nil {
		return err
	}

	activation := borrowConnScope(cloneConn, projectionTargetLive)
	// The clone is a private copy owned by this preflight; no other writer exists.
	if err := activateSchema(activation, models, defaultActivationRetryPolicy()); err != nil {
		return fmt.Errorf("isolated activation clone rejected existing database: %w", err)
	}
	return nil
}
