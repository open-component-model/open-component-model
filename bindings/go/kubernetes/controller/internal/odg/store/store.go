package store

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Errors of the store. Unlike a failing statement, none of them leaves a transaction
// unusable.
var (
	// ErrNotFound is returned when the row a method is about does not exist.
	ErrNotFound = errors.New("not found")
	// ErrOperationActive is returned by CreateOperation when an operation of the same kind
	// and subject, or another triage policy activation, is pending or running.
	ErrOperationActive = errors.New("an operation of this kind is already pending or running")
	// ErrTenantConflict is returned by PutPolicy when the policy exists under another tenant.
	ErrTenantConflict = errors.New("the scan policy belongs to another tenant")
	// ErrClusterConflict is returned by PutPolicy when the policy is stored with the uid
	// of one cluster in its origin and the put names the uid of another.
	ErrClusterConflict = errors.New("the scan policy is mirrored from a cluster with another uid")
	// ErrLeaseLost is returned when a caller acts on something it no longer holds: a
	// worker on a task or an operation whose lease expired and that was reaped, claimed
	// by someone else or is gone; an expansion on a policy that was put again or deleted
	// since it was claimed; a summariser on a summary that was claimed again.
	ErrLeaseLost = errors.New("the lease is lost")
	// ErrNotFailed is returned by Retry for a task that is not in state failed.
	ErrNotFailed = errors.New("the task has not failed")
	// ErrInvalidPageToken is returned by a list for a page token it did not issue.
	ErrInvalidPageToken = errors.New("invalid page token")
	// ErrOtherTenant is returned by SetPolicyResources when a resource it is given
	// belongs to another tenant than the scan policy: a policy selects usages of its own
	// tenant only.
	ErrOtherTenant = errors.New("the resource belongs to another tenant than the scan policy")
	// ErrFindingNotKeyed is matched by the error for a finding that cannot be stored
	// because of what it says: it has no type, its data is no object, or the key and the
	// subjects findings are stored by cannot be worked out from its data (the triage
	// library decides that). CommitScan and UpsertFindings return it, wrapped with what
	// is wrong, before they write anything. Sending the same finding again fails again.
	ErrFindingNotKeyed = errors.New("the finding cannot be keyed")
)

// ReportError is the error of [Queries.CommitScan] for a report that is refused for its
// content: committing the same report again fails the same way. Err says what is wrong
// and matches the cause ([ErrFindingNotKeyed]). Nothing of the report was written, and a
// caller's transaction stays usable.
//
// A worker that gets it stops retrying the scan, and an API answers it as a mistake of
// the request. Every other error of CommitScan is about the state of the store or the
// database and may pass.
type ReportError struct {
	Err error
}

func (e *ReportError) Error() string {
	return "the report is refused: " + e.Err.Error()
}

func (e *ReportError) Unwrap() error {
	return e.Err
}

// ConnConfig says where the database is and who logs in.
//
// It is deliberately not a URL: host, port, database and TLS mode come from
// odg.config, user and password from the credential graph.
type ConnConfig struct {
	Host     string
	Port     int
	Database string
	// SSLMode is disable, require, verify-ca or verify-full.
	SSLMode  string
	User     string
	Password string
}

// dsn renders the part of the configuration that pgx has to parse itself: the TLS mode
// and the server name for certificate verification only take effect that way.
func (c ConnConfig) dsn() string {
	quote := func(value string) string {
		return "'" + strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(value) + "'"
	}
	var b strings.Builder
	b.WriteString("host=" + quote(c.Host))
	if c.Port != 0 {
		b.WriteString(" port=" + strconv.Itoa(c.Port))
	}
	b.WriteString(" dbname=" + quote(c.Database))
	if c.SSLMode != "" {
		b.WriteString(" sslmode=" + quote(c.SSLMode))
	}
	return b.String()
}

// db is what a pool and a transaction have in common.
type db interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Begin(ctx context.Context) (pgx.Tx, error)
}

// Queries is the method set of the store: everything that reads or writes data.
//
// It is not used on its own. A [Store] runs the methods on the connection pool, each one
// atomic by itself; a [Tx] runs them inside one transaction. See the package
// documentation.
type Queries struct {
	db db
	// tx is set when db is a transaction.
	tx bool
	// readOnly is set when db is a transaction that only reads (Store.Snapshot).
	readOnly bool
	// advisories holds the data of advisories that were read, by row. It is shared by
	// the store and its transactions; which of them read through it says
	// cachesAdvisories.
	advisories *advisoryCache
	// policies holds the triage policies that were read, by hash. It is shared by the
	// store and its transactions.
	policies *policyCache
	// stale collects the policy summaries a transaction makes out of date. They are marked
	// with the last statement before the transaction commits (see staleSummaries). It is
	// set exactly when tx is.
	stale *staleSummaries
	// former collects the artifacts a transaction took usages away from, by linking them
	// to another artifact or to none. The assessment of those usages locks them with the
	// artifacts the usages are (see formerArtifacts). It is set exactly when tx is.
	former *formerArtifacts
	// retried counts the transactions that were run again because the database ended
	// them. It is shared by the store and its transactions.
	retried *atomic.Int64
}

// txRetries is how often a transaction that the database ended as the victim of a
// deadlock, or because it could not be serialised, is run again before the error is
// returned.
const txRetries = 3

// txRetryPause is the pause before the first retry; every further one waits that much
// longer.
const txRetryPause = 20 * time.Millisecond

// SQLSTATE codes of the errors a transaction is retried after: the database rolled it
// back as a whole, and running it again is expected to succeed.
const (
	sqlstateSerializationFailure = "40001"
	sqlstateDeadlockDetected     = "40P01"
)

// retryable reports whether err says that the database ended a transaction which can be
// run again.
func retryable(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && (pgErr.Code == sqlstateDeadlockDetected || pgErr.Code == sqlstateSerializationFailure)
}

// again reports whether a failed attempt is followed by another one, and waits before
// it. attempt counts from 1.
func (q Queries) again(ctx context.Context, attempt int, err error) bool {
	if attempt > txRetries || !retryable(err) || ctx.Err() != nil {
		return false
	}
	q.retried.Add(1)
	slog.WarnContext(ctx, "the database ended a transaction; it is run again", "attempt", attempt, "error", err.Error())
	select {
	case <-ctx.Done():
		return false
	case <-time.After(time.Duration(attempt) * txRetryPause):
		return true
	}
}

// transact runs fn in a transaction of its own: committed when fn returns nil, rolled
// back otherwise. The summaries fn made out of date are marked with the last statement
// before the commit. A transaction the database ended as the victim of a deadlock is run
// again, fn included, at most txRetries times.
func (q Queries) transact(ctx context.Context, fn func(q Queries) error) error {
	for attempt := 1; ; attempt++ {
		err := pgx.BeginFunc(ctx, q.db, func(tx pgx.Tx) error {
			inner := Queries{
				db: tx, tx: true, advisories: q.advisories, policies: q.policies,
				stale: new(staleSummaries), former: new(formerArtifacts), retried: q.retried,
			}
			if err := fn(inner); err != nil {
				return err
			}
			return inner.stale.flush(ctx, tx)
		})
		if err == nil || !q.again(ctx, attempt, err) {
			return err
		}
	}
}

// atomic runs fn so that its statements succeed or fail together: inside the caller's
// transaction when there is one, in a transaction of its own otherwise (see transact;
// fn then runs again after a deadlock, so it must not add to what an earlier run left
// in the variables it captures).
func (q Queries) atomic(ctx context.Context, fn func(q Queries) error) error {
	if q.tx {
		return fn(q)
	}
	return q.transact(ctx, fn)
}

// undoable is atomic for a method that may give up after it has written, with one of the
// errors that leave a caller's transaction usable: inside a caller's transaction fn runs
// in a savepoint, and an error takes back what fn wrote and nothing else.
func (q Queries) undoable(ctx context.Context, fn func(q Queries) error) error {
	if !q.tx {
		return q.transact(ctx, fn)
	}
	before := *q.stale
	err := pgx.BeginFunc(ctx, q.db, func(savepoint pgx.Tx) error {
		inner := q
		inner.db = savepoint
		return fn(inner)
	})
	if err != nil {
		q.stale.rewind(before)
	}
	return err
}

// single runs fn, which executes one statement. Outside a transaction that statement is
// a transaction by itself and is run again when the database ended it as the victim of a
// deadlock; inside one the error goes to the caller, whose transaction is run again as a
// whole.
func (q Queries) single(ctx context.Context, fn func() error) error {
	for attempt := 1; ; attempt++ {
		err := fn()
		if err == nil || q.tx || !q.again(ctx, attempt, err) {
			return err
		}
	}
}

// Store is the database of the service. It is safe for concurrent use.
type Store struct {
	Queries

	pool *pgxpool.Pool
}

// Tx is one transaction of a [Store]. It is valid inside the function it was passed to
// and must not be used by several goroutines at once.
type Tx struct {
	Queries
}

// Open connects to the database with a pool of at most maxConns connections and checks
// that it answers.
//
// A server that asks for an MD5 or a cleartext password is refused: MD5 is not available
// in FIPS 140-3 mode (pgx would panic in a pool goroutine), and a password is never sent
// in the clear. SCRAM-SHA-256 is what PostgreSQL has used by default since version 14.
func Open(ctx context.Context, cfg ConnConfig, maxConns int32) (*Store, error) {
	if cfg.Host == "" || cfg.Database == "" {
		return nil, errors.New("opening the database: host and database name are required")
	}
	if maxConns < 1 {
		return nil, fmt.Errorf("opening the database: at least one connection is needed, got %d", maxConns)
	}
	poolCfg, err := pgxpool.ParseConfig(cfg.dsn())
	if err != nil {
		return nil, fmt.Errorf("opening the database: %w", err)
	}
	poolCfg.ConnConfig.User = cfg.User
	poolCfg.ConnConfig.Password = cfg.Password
	poolCfg.ConnConfig.RequireAuth = "!md5,!password"
	poolCfg.ConnConfig.Tracer = newQueryTracer()
	poolCfg.MaxConns = maxConns
	poolCfg.AfterConnect = func(_ context.Context, conn *pgx.Conn) error {
		// Times are returned in UTC, whatever the time zone of the process or the session.
		conn.TypeMap().RegisterType(&pgtype.Type{
			Name:  "timestamptz",
			OID:   pgtype.TimestamptzOID,
			Codec: &pgtype.TimestamptzCodec{ScanLocation: time.UTC},
		})
		return nil
	}

	pool, err := pgxpool.NewWithConfig(ctx, poolCfg)
	if err != nil {
		return nil, fmt.Errorf("opening the database: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("connecting to the database %q on %s: %w", cfg.Database, cfg.Host, err)
	}
	return &Store{Queries: Queries{
		db: pool, advisories: newAdvisoryCache(AdvisoryCacheEntries, AdvisoryCacheBytes), policies: new(policyCache), retried: new(atomic.Int64),
	}, pool: pool}, nil
}

// Close closes every connection. It waits for the ones in use to be returned.
func (s *Store) Close() {
	s.pool.Close()
}

// Ping checks that the database answers.
func (s *Store) Ping(ctx context.Context) error {
	return s.pool.Ping(ctx)
}

// InTx runs fn in one transaction: committed when fn returns nil, rolled back when it
// returns an error or panics. The error of fn is returned unchanged.
//
// When the database ends the transaction as the victim of a deadlock (or because it
// could not be serialised), everything is rolled back and fn is called again with a new
// transaction, up to three more times; after that the error of the database is
// returned. fn therefore keeps nothing of a call that failed: what it reports to its
// caller it assigns anew in every call, and it does nothing outside the database that
// must happen once. Deadlocks are not expected between callers that follow the lock
// order of the package documentation; the retry is what keeps one from losing work.
func (s *Store) InTx(ctx context.Context, fn func(tx *Tx) error) error {
	return s.transact(ctx, func(q Queries) error {
		return fn(&Tx{Queries: q})
	})
}

// Snapshot runs fn in a read-only transaction that sees the database as it was when the
// transaction began, whatever is committed while fn runs: what fn reads with several
// statements, page after page, belongs together. It is for reads that become one
// document. fn only reads: a method that writes fails in it. Nothing is run again.
func (s *Store) Snapshot(ctx context.Context, fn func(tx *Tx) error) error {
	options := pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}
	return pgx.BeginTxFunc(ctx, s.pool, options, func(tx pgx.Tx) error {
		return fn(&Tx{Queries: Queries{
			db: tx, tx: true, readOnly: true, advisories: s.advisories, policies: s.policies,
			stale: new(staleSummaries), former: new(formerArtifacts), retried: s.retried,
		}})
	})
}

// Page sizes of lists.
const (
	// DefaultPageSize is used when a Page names no size.
	DefaultPageSize = 50
	// MaxPageSize is the largest page a list returns.
	MaxPageSize = 500
)

// Page selects one page of a list.
type Page struct {
	// Size is the number of rows wanted: DefaultPageSize when it is not positive, at most
	// MaxPageSize.
	Size int
	// Token is the token a previous call of the same list returned, or empty for the
	// first page.
	Token string
}

func (p Page) limit() int {
	switch {
	case p.Size <= 0:
		return DefaultPageSize
	case p.Size > MaxPageSize:
		return MaxPageSize
	default:
		return p.Size
	}
}

// pageTokenSeparator cannot occur in a part: parts are numbers, timestamps and ids of
// policies, none of which holds a control character.
const pageTokenSeparator = "\x1f"

// pageToken renders the position after the last row of a page. list names the list and
// its order, so that the token of one list is refused by another.
func pageToken(list string, parts ...string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(list + pageTokenSeparator + strings.Join(parts, pageTokenSeparator)))
}

// parsePageToken returns the parts of a token of the given list. An empty token has none.
func parsePageToken(list, token string, parts int) ([]string, error) {
	if token == "" {
		return nil, nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		return nil, ErrInvalidPageToken
	}
	fields := strings.Split(string(raw), pageTokenSeparator)
	if len(fields) != parts+1 || fields[0] != list {
		return nil, ErrInvalidPageToken
	}
	return fields[1:], nil
}

func parseTokenInt(s string) (int64, error) {
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0, ErrInvalidPageToken
	}
	return n, nil
}

func parseTokenTime(s string) (time.Time, error) {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}, ErrInvalidPageToken
	}
	return t, nil
}

func formatTokenTime(t time.Time) string {
	return t.UTC().Format(time.RFC3339Nano)
}

// Tenants says which tenants a read may show. The zero value shows nothing.
//
// A scan policy and a usage (a resource row) each belong to exactly one tenant, and so
// does a rescoring; the empty tenant is a tenant like any other for policies and usages
// (imports and uploads that name no tenant are usages of it), and for a rescoring it
// means that the rescoring applies to the usages of every tenant. What belongs to an
// artifact (its scans, its tasks, the events of its findings) is shown when a usage of
// the artifact is.
type Tenants struct {
	all   bool
	names []string
}

// AllTenants shows everything, whatever the tenant.
func AllTenants() Tenants {
	return Tenants{all: true}
}

// OnlyTenants shows what belongs to one of the named tenants. The empty name is the
// empty tenant. Without a name nothing is shown.
func OnlyTenants(names ...string) Tenants {
	if names == nil {
		names = []string{}
	}
	return Tenants{names: names}
}

// arg is the statement argument of a visibility condition: NULL shows everything.
func (t Tenants) arg() any {
	if t.all {
		return nil
	}
	if t.names == nil {
		return []string{}
	}
	return t.names
}

// conditions collects the WHERE clause of a list and its arguments.
type conditions struct {
	sql  []string
	args []any
}

// arg adds an argument and returns its placeholder.
func (c *conditions) arg(value any) string {
	c.args = append(c.args, value)
	return "$" + strconv.Itoa(len(c.args))
}

// add adds a condition. Every "?" in it stands for the one argument.
func (c *conditions) add(condition string, value any) {
	c.sql = append(c.sql, strings.ReplaceAll(condition, "?", c.arg(value)))
}

// where renders the clause, or nothing when there is no condition.
func (c *conditions) where() string {
	if len(c.sql) == 0 {
		return ""
	}
	return " WHERE " + strings.Join(c.sql, " AND ")
}

// resourceVisible is the condition that a usage whose tenant is the given column is
// visible with the tenants of the placeholder (see Tenants).
func resourceVisible(tenant, placeholder string) string {
	return "(" + placeholder + "::text[] IS NULL OR " + tenant + " = ANY(" + placeholder + "::text[]))"
}

// usageVisible is the condition that a usage of the artifact of the given id column is
// visible with the tenants of the placeholder: what belongs to an artifact is shown to
// whoever sees one of its usages.
func usageVisible(artifactID, placeholder string) string {
	return "EXISTS (SELECT 1 FROM resources vr WHERE vr.artifact_id = " + artifactID +
		" AND vr.tenant = ANY(" + placeholder + "::text[]))"
}

// nullIfEmpty turns an empty text into NULL.
func nullIfEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// jsonOr returns the document, or the fallback for an empty one.
func jsonOr(document []byte, fallback string) []byte {
	if len(document) == 0 {
		return []byte(fallback)
	}
	return document
}

// collect reads every row with scan.
func collect[T any](rows pgx.Rows, err error, scan func(pgx.Row) (T, error)) ([]T, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []T
	for rows.Next() {
		item, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

// one reads the single row of a statement: nil without error when there is none.
func one[T any](row pgx.Row, scan func(pgx.Row) (T, error)) (*T, error) {
	item, err := scan(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &item, nil
}

// found turns "no row" into ErrNotFound.
func found[T any](item *T, err error) (*T, error) {
	if err != nil {
		return nil, err
	}
	if item == nil {
		return nil, ErrNotFound
	}
	return item, nil
}
