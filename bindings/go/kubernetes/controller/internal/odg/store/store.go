package store

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"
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
	// ErrLeaseLost is returned when a worker acts on a task or an operation it no longer
	// holds: its lease expired and the row was reaped, claimed by someone else or is gone.
	ErrLeaseLost = errors.New("the lease is lost")
	// ErrNotFailed is returned by Retry for a task that is not in state failed.
	ErrNotFailed = errors.New("the task has not failed")
	// ErrInvalidPageToken is returned by a list for a page token it did not issue.
	ErrInvalidPageToken = errors.New("invalid page token")
)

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
}

// atomic runs fn so that its statements succeed or fail together: inside the caller's
// transaction when there is one, in a transaction of its own otherwise.
func (q Queries) atomic(ctx context.Context, fn func(q Queries) error) error {
	if q.tx {
		return fn(q)
	}
	return pgx.BeginFunc(ctx, q.db, func(tx pgx.Tx) error {
		return fn(Queries{db: tx, tx: true})
	})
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
	return &Store{Queries: Queries{db: pool}, pool: pool}, nil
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
func (s *Store) InTx(ctx context.Context, fn func(tx *Tx) error) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		return fn(&Tx{Queries: Queries{db: tx, tx: true}})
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
// A scan policy belongs to one tenant. A resource is visible with every tenant whose
// policies select it or once selected it, and a resource that was uploaded or imported
// is visible with the empty tenant.
type Tenants struct {
	all   bool
	names []string
}

// AllTenants shows everything, whatever the tenant.
func AllTenants() Tenants {
	return Tenants{all: true}
}

// OnlyTenants shows what belongs to one of the named tenants. The empty name stands for
// what belongs to no tenant.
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

// resourceVisible is the condition that the resource with the given id column and origin
// column is visible with the tenants of the placeholder (see Tenants).
func resourceVisible(id, origin, placeholder string) string {
	return "(" + placeholder + "::text[] IS NULL" +
		" OR (" + origin + " <> 'policy' AND '' = ANY(" + placeholder + "::text[]))" +
		" OR EXISTS (SELECT 1 FROM policy_resources vpr JOIN scan_policies vp ON vp.id = vpr.policy_id" +
		" WHERE vpr.resource_id = " + id + " AND vp.tenant = ANY(" + placeholder + "::text[])))"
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
