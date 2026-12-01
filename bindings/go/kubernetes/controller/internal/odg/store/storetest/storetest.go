// Package storetest gives tests and benchmarks a PostgreSQL to run the store against.
//
// One server (a postgres:17 container) is shared by everything that runs in a test
// binary; every test gets a database of its own on it, so tests are isolated and can
// run in parallel. Nothing is started for a test that is skipped: [New] skips under
// -short, which is how `go test -short ./...` stays free of containers.
//
// A test binary that uses the package hands its TestMain to [Main], which stops the
// server when the tests are done:
//
//	func TestMain(m *testing.M) { storetest.Main(m) }
package storetest

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/postgres"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
)

// Image is the PostgreSQL image the server runs.
const Image = "postgres:17"

const (
	user = "odg"
	// maintenanceDB is the database the server is created with; databases are created
	// through it.
	maintenanceDB = "postgres"
	templateDB    = "odg_template"
	// maxConnections is generous: every test has a pool of its own.
	maxConnections = 500
	// startTimeout bounds starting the container (the image is expected to be local).
	startTimeout = 3 * time.Minute
	// MaxConns is the size of the connection pool of a store that New opens.
	MaxConns = 24
)

// Option configures a Server.
type Option func(*options)

type options struct {
	durable  bool
	hostAuth string
}

// Durable makes the server write and flush to disk as a production server does. The
// default trades that for speed (fsync off), which is right for tests and wrong for
// measuring anything that commits.
func Durable() Option {
	return func(o *options) { o.durable = true }
}

// HostAuthMethod sets the authentication method the server asks network clients for
// (pg_hba.conf), for example "md5". The default is the image's: scram-sha-256.
func HostAuthMethod(method string) Option {
	return func(o *options) { o.hostAuth = method }
}

// Server is a PostgreSQL server in a container.
type Server struct {
	container *postgres.PostgresContainer
	host      string
	port      int
	secret    string
	admin     *pgxpool.Pool

	mu       sync.Mutex // serialises CREATE DATABASE
	template bool       // the migrated template database exists
	seq      int
}

// Start runs a server and waits until it accepts connections.
func Start(ctx context.Context, opts ...Option) (*Server, error) {
	var o options
	for _, opt := range opts {
		opt(&o)
	}
	// The login is made up per server: no literal that a secret scanner could take for one.
	random := make([]byte, 16)
	if _, err := rand.Read(random); err != nil {
		return nil, err
	}
	s := &Server{secret: hex.EncodeToString(random)}

	cmd := []string{"postgres", "-c", "max_connections=" + strconv.Itoa(maxConnections)}
	if !o.durable {
		cmd = append(cmd, "-c", "fsync=off", "-c", "synchronous_commit=off", "-c", "full_page_writes=off")
	}
	ctx, cancel := context.WithTimeout(ctx, startTimeout)
	defer cancel()
	run := []testcontainers.ContainerCustomizer{
		postgres.WithDatabase(maintenanceDB),
		postgres.WithUsername(user),
		postgres.WithPassword(s.secret),
		postgres.BasicWaitStrategies(),
		testcontainers.WithCmd(cmd...),
	}
	if o.hostAuth != "" {
		run = append(run, testcontainers.WithEnv(map[string]string{"POSTGRES_HOST_AUTH_METHOD": o.hostAuth}))
	}
	container, err := postgres.Run(ctx, Image, run...)
	if err != nil {
		if container != nil {
			_ = testcontainers.TerminateContainer(container)
		}
		return nil, fmt.Errorf("starting %s: %w", Image, err)
	}
	s.container = container

	if err := s.connect(ctx); err != nil {
		_ = testcontainers.TerminateContainer(container)
		return nil, fmt.Errorf("connecting to %s: %w", Image, err)
	}
	return s, nil
}

func (s *Server) connect(ctx context.Context) error {
	host, err := s.container.Host(ctx)
	if err != nil {
		return err
	}
	port, err := s.container.MappedPort(ctx, "5432/tcp")
	if err != nil {
		return err
	}
	s.host, s.port = host, int(port.Num())
	s.admin, err = OpenPool(ctx, s.Config(maintenanceDB), 4)
	return err
}

// Stop removes the server and everything in it.
func (s *Server) Stop() error {
	if s.admin != nil {
		s.admin.Close()
	}
	return testcontainers.TerminateContainer(s.container)
}

// Config returns the connection configuration of a database of the server.
func (s *Server) Config(database string) store.ConnConfig {
	return store.ConnConfig{
		Host: s.host, Port: s.port, Database: database, SSLMode: "disable", User: user, Password: s.secret,
	}
}

// EmptyDatabase creates a database without any table and returns how to connect to it.
func (s *Server) EmptyDatabase(ctx context.Context) (store.ConnConfig, error) {
	return s.createDatabase(ctx, "")
}

// MigratedDatabase creates a database with the schema of the store and returns how to
// connect to it. The schema is migrated once and copied for every further database.
func (s *Server) MigratedDatabase(ctx context.Context) (store.ConnConfig, error) {
	return s.createDatabase(ctx, templateDB)
}

func (s *Server) createDatabase(ctx context.Context, template string) (store.ConnConfig, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if template != "" && !s.template {
		if _, err := s.admin.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{templateDB}.Sanitize()); err != nil {
			return store.ConnConfig{}, fmt.Errorf("creating the template database: %w", err)
		}
		st, err := store.Open(ctx, s.Config(templateDB), 2)
		if err != nil {
			return store.ConnConfig{}, err
		}
		err = st.Migrate(ctx)
		st.Close() // a database with connections cannot be a template
		if err != nil {
			return store.ConnConfig{}, err
		}
		s.template = true
	}

	s.seq++
	name := "odg_" + strconv.Itoa(s.seq)
	statement := "CREATE DATABASE " + pgx.Identifier{name}.Sanitize()
	if template != "" {
		statement += " TEMPLATE " + pgx.Identifier{template}.Sanitize()
	}
	if _, err := s.admin.Exec(ctx, statement); err != nil {
		return store.ConnConfig{}, fmt.Errorf("creating database %s: %w", name, err)
	}
	return s.Config(name), nil
}

// DropDatabase removes a database, closing the connections that are still open to it.
func (s *Server) DropDatabase(ctx context.Context, database string) error {
	_, err := s.admin.Exec(ctx, "DROP DATABASE IF EXISTS "+pgx.Identifier{database}.Sanitize()+" WITH (FORCE)")
	return err
}

// OpenPool opens a plain pgx pool: the way tests and benchmarks arrange and inspect rows
// that the store has no method for.
func OpenPool(ctx context.Context, cfg store.ConnConfig, maxConns int32) (*pgxpool.Pool, error) {
	poolCfg, err := pgxpool.ParseConfig("host=" + cfg.Host + " port=" + strconv.Itoa(cfg.Port) + " dbname=" + cfg.Database + " sslmode=" + cfg.SSLMode)
	if err != nil {
		return nil, err
	}
	poolCfg.ConnConfig.User = cfg.User
	poolCfg.ConnConfig.Password = cfg.Password
	poolCfg.MaxConns = maxConns
	pool, err := pgxpool.NewWithConfig(ctx, poolCfg)
	if err != nil {
		return nil, err
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, err
	}
	return pool, nil
}

// The server shared by the tests of one test binary.
var (
	sharedOnce sync.Once
	shared     *Server
	errShared  error
)

// Shared returns the server of the test binary, starting it on first use. A test in
// -short mode is skipped instead.
func Shared(tb testing.TB) *Server {
	tb.Helper()
	if testing.Short() {
		tb.Skip("needs a PostgreSQL container: skipped with -short")
	}
	sharedOnce.Do(func() {
		shared, errShared = Start(context.Background())
	})
	if errShared != nil {
		tb.Fatalf("starting the PostgreSQL server of the tests: %v", errShared)
	}
	return shared
}

// Main runs the tests of a test binary and then stops the shared server, if one was
// started.
func Main(m *testing.M) {
	code := m.Run()
	if shared != nil {
		if err := shared.Stop(); err != nil && code == 0 {
			code = 1
		}
	}
	os.Exit(code)
}

// DB is the database of one test.
type DB struct {
	// Config is how to connect to the database.
	Config store.ConnConfig
	// Store is the store on the database.
	Store *store.Store
	// Pool is a plain connection pool to the same database.
	Pool *pgxpool.Pool
}

// New returns a database of its own for the test, with the schema of the store, on the
// shared server. Everything is closed and removed when the test ends. The test is
// skipped in -short mode.
func New(tb testing.TB) *DB {
	tb.Helper()
	server := Shared(tb)
	db, err := server.OpenDB(tb.Context(), MaxConns)
	if err != nil {
		tb.Fatalf("creating the database of the test: %v", err)
	}
	tb.Cleanup(func() {
		db.Close()
		drop(tb, server, db.Config.Database)
	})
	return db
}

// OpenDB creates a database with the schema of the store on the server and opens a
// store, with a pool of maxConns connections, and a plain pool on it. It is for callers
// that keep a database longer than one test, as benchmarks do; close it with DB.Close.
func (s *Server) OpenDB(ctx context.Context, maxConns int32) (*DB, error) {
	cfg, err := s.MigratedDatabase(ctx)
	if err != nil {
		return nil, err
	}
	st, err := store.Open(ctx, cfg, maxConns)
	if err != nil {
		return nil, err
	}
	pool, err := OpenPool(ctx, cfg, 4)
	if err != nil {
		st.Close()
		return nil, err
	}
	return &DB{Config: cfg, Store: st, Pool: pool}, nil
}

// Close closes the store and the plain pool of the database.
func (db *DB) Close() {
	db.Pool.Close()
	db.Store.Close()
}

// NewEmpty returns how to connect to a database without any table on the shared server,
// for tests of the migration itself. The database is removed when the test ends. The
// test is skipped in -short mode.
func NewEmpty(tb testing.TB) store.ConnConfig {
	tb.Helper()
	server := Shared(tb)
	cfg, err := server.EmptyDatabase(tb.Context())
	if err != nil {
		tb.Fatalf("creating the database of the test: %v", err)
	}
	tb.Cleanup(func() { drop(tb, server, cfg.Database) })
	return cfg
}

func drop(tb testing.TB, server *Server, database string) {
	tb.Helper()
	// The context of the test is cancelled by the time cleanups run.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := server.DropDatabase(ctx, database); err != nil {
		tb.Logf("dropping database %s: %v", database, err)
	}
}

// Exec runs a statement on the plain pool and fails the test when it fails.
func (db *DB) Exec(tb testing.TB, sql string, args ...any) {
	tb.Helper()
	if _, err := db.Pool.Exec(tb.Context(), sql, args...); err != nil {
		tb.Fatalf("%s: %v", sql, err)
	}
}

// Value returns the single value a query on the plain pool of db yields and fails the
// test when the query fails or returns no row.
func Value[T any](tb testing.TB, db *DB, sql string, args ...any) T {
	tb.Helper()
	var value T
	err := db.Pool.QueryRow(tb.Context(), sql, args...).Scan(&value)
	if errors.Is(err, pgx.ErrNoRows) {
		tb.Fatalf("%s: no row", sql)
	}
	if err != nil {
		tb.Fatalf("%s: %v", sql, err)
	}
	return value
}

// Now returns the present time of the database. It is the only clock the store compares
// times with, so it is the clock of a test as well: the one of the test process is
// another clock, and the one of the database may step back (the virtual machine of a
// container runtime under load does, a second at a time). A test therefore takes "now"
// from here, arranges what must be due or expired with a margin of minutes, and calls
// [DB.Settle] before it claims work that became due a moment ago.
func (db *DB) Now(tb testing.TB) time.Time {
	tb.Helper()
	return Value[time.Time](tb, db, `SELECT clock_timestamp()`).UTC()
}

// Settle moves what became due just now an hour into the past: pending and waiting
// tasks and policies to expand whose time lies within twenty seconds of the present. A
// claim that follows finds them even when the clock of the database stepped back in
// between, which would otherwise hide them for the length of the step. What is not due
// for a minute or more, and what has been due for longer, keeps its time.
func (db *DB) Settle(tb testing.TB) {
	tb.Helper()
	const window = `BETWEEN now() - interval '20 seconds' AND now() + interval '20 seconds'`
	db.Exec(tb, `UPDATE scan_tasks SET not_before = not_before - interval '1 hour'
		WHERE state IN ('pending', 'waiting') AND not_before `+window)
	db.Exec(tb, `UPDATE scan_policies SET next_expand_at = next_expand_at - interval '1 hour'
		WHERE deleted_at IS NULL AND next_expand_at `+window)
}
