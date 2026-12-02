package importer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/importer/legacymodel"
)

// Login resolves the user and the password of a PostgreSQL database.
type Login func(ctx context.Context, host string, port int, database string) (user, password string, err error)

// Source is the database of an odg-core installation, opened for reading. It is one
// connection: an import reads it from one goroutine.
type Source struct {
	conn     *pgx.Conn
	host     string
	port     int
	database string
}

// OpenSource connects to the legacy database a URL names
// (postgres://[user[:password]@]host[:port]/database[?sslmode=…]).
//
// A URL without user gets its login from login, which the odg binary answers from the
// credential graph by the consumer identity PostgreSQL/v1 of host, port and database:
// the URL of a job then carries no secret. Every transaction of the connection is read
// only. As for the database of the service, a server that asks for an MD5 or a
// cleartext password is refused.
func OpenSource(ctx context.Context, rawURL string, login Login) (*Source, error) {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		// The error of url.Parse repeats its input, which may hold a password.
		return nil, errors.New("the URL of the legacy database cannot be parsed: it must be of the form postgres://host[:port]/database")
	}
	if parsed.Scheme != "postgres" && parsed.Scheme != "postgresql" {
		return nil, fmt.Errorf("the URL of the legacy database has the scheme %q: it must be of the form postgres://host[:port]/database", parsed.Scheme)
	}
	cfg, err := pgx.ParseConfig(rawURL)
	if err != nil {
		return nil, fmt.Errorf("the URL of the legacy database: %w", err)
	}
	if cfg.Host == "" || cfg.Database == "" {
		return nil, errors.New("the URL of the legacy database names no host or no database")
	}
	source := &Source{host: cfg.Host, port: int(cfg.Port), database: cfg.Database}
	if parsed.User == nil || parsed.User.Username() == "" {
		if login == nil {
			return nil, fmt.Errorf("the URL of the legacy %s names no user", source.Name())
		}
		if cfg.User, cfg.Password, err = login(ctx, source.host, source.port, source.database); err != nil {
			return nil, fmt.Errorf("legacy database: %w", err)
		}
	}
	cfg.RequireAuth = "!md5,!password"
	if cfg.RuntimeParams == nil {
		cfg.RuntimeParams = map[string]string{}
	}
	cfg.RuntimeParams["default_transaction_read_only"] = "on"
	cfg.RuntimeParams["application_name"] = "odg import-legacy"

	if source.conn, err = pgx.ConnectConfig(ctx, cfg); err != nil {
		return nil, fmt.Errorf("connecting to the legacy %s: %w", source.Name(), err)
	}
	return source, nil
}

// Close closes the connection.
func (s *Source) Close(ctx context.Context) error {
	return s.conn.Close(ctx)
}

// Name describes the source for messages.
func (s *Source) Name() string {
	return fmt.Sprintf("database %q on %s:%d", s.database, s.host, s.port)
}

// Fingerprint identifies the source: the SHA-256, in hexadecimal, of
// "<host>:<port>/<database>". It is the subject of the operation of its import.
func (s *Source) Fingerprint() string {
	return Fingerprint(s.host, s.port, s.database)
}

// Fingerprint returns the fingerprint of the legacy database with the given
// coordinates.
func Fingerprint(host string, port int, database string) string {
	sum := sha256.Sum256([]byte(host + ":" + strconv.Itoa(port) + "/" + database))
	return hex.EncodeToString(sum[:])
}

// selection is a part of the table artefact_metadata that is read on its own.
type selection string

// The selections. Three of them make up the table: every row is a rescoring, scan
// information or something else. The fourth is the findings among the rest.
const (
	selectRescorings selection = `type = 'rescorings'`
	selectScanInfos  selection = `type = 'meta/artefact_scan_info'`
	selectOthers     selection = `(type IS NULL OR type NOT IN ('rescorings', 'meta/artefact_scan_info'))`
	selectFindings   selection = `type LIKE 'finding/%'`
)

// entryColumns are the columns of artefact_metadata (src/deliverydb/model.py:32-62) as
// scanEntry reads them. The JSON columns are of type json there; as text they are read
// the same whatever type an installation gave them.
const entryColumns = `id::text, creation_date, COALESCE(type, ''), COALESCE(component_name, ''), COALESCE(component_version, ''),
	COALESCE(artefact_kind, ''), COALESCE(artefact_name, ''), COALESCE(artefact_version, ''), COALESCE(artefact_type, ''),
	artefact_extra_id::text, meta::text, data::text, COALESCE(datasource, ''), COALESCE(referenced_type, ''),
	discovery_date, COALESCE(allowed_processing_time, '')`

func scanEntry(row pgx.Row) (legacymodel.Entry, error) {
	var (
		e                   legacymodel.Entry
		created, discovered *time.Time
		extra, meta, data   []byte
	)
	err := row.Scan(&e.ID, &created, &e.Type, &e.ComponentName, &e.ComponentVersion, &e.ArtefactKind, &e.ArtefactName,
		&e.ArtefactVersion, &e.ArtefactType, &extra, &meta, &data, &e.Datasource, &e.ReferencedType, &discovered,
		&e.AllowedProcessingTime)
	if err != nil {
		return legacymodel.Entry{}, err
	}
	e.ExtraIdentity, e.Meta, e.Data = extra, meta, data
	if created != nil {
		e.CreationDate = created.UTC()
	}
	if discovered != nil {
		e.DiscoveryDate = discovered.UTC()
	}
	return e, nil
}

// extent is how much there is to import.
type extent struct {
	// rows is the number of rows of the table, findings how many of them are findings.
	rows     int64
	findings int64
	// first is when the oldest row was created, firstScan when the oldest scan
	// information was; the zero time when there is none.
	first     time.Time
	firstScan time.Time
}

// extent reads how much there is to import, with one pass over the table.
func (s *Source) extent(ctx context.Context) (extent, error) {
	var (
		e                extent
		first, firstScan *time.Time
	)
	err := s.conn.QueryRow(ctx, `
SELECT count(*), count(*) FILTER (WHERE `+string(selectFindings)+`),
       min(creation_date), min(creation_date) FILTER (WHERE `+string(selectScanInfos)+`)
FROM artefact_metadata`).Scan(&e.rows, &e.findings, &first, &firstScan)
	if err != nil {
		return extent{}, fmt.Errorf("reading the extent of the legacy %s: %w", s.Name(), err)
	}
	if first != nil {
		e.first = first.UTC()
	}
	if firstScan != nil {
		e.firstScan = firstScan.UTC()
	}
	return e, nil
}

// entries returns the next rows of a selection after the row with the given id, at most
// limit, in the order of the primary key. An empty id is the start. Fewer rows than
// limit mean that there are no more.
//
// The position is the key of the last row read, not an offset: a batch costs what it
// reads, however far into the table it is.
func (s *Source) entries(ctx context.Context, which selection, after string, limit int) ([]legacymodel.Entry, error) {
	rows, err := s.conn.Query(ctx, `
SELECT `+entryColumns+`
FROM artefact_metadata
WHERE `+string(which)+` AND id > $1::bpchar
ORDER BY id
LIMIT $2`, after, limit)
	if err != nil {
		return nil, fmt.Errorf("reading the legacy %s: %w", s.Name(), err)
	}
	entries, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (legacymodel.Entry, error) { return scanEntry(row) })
	if err != nil {
		return nil, fmt.Errorf("reading the legacy %s: %w", s.Name(), err)
	}
	return entries, nil
}

// rescorings calls fn with the rescorings that are bound to one of the components, or,
// without components, with those that are bound to none, in the order of the primary
// key. Together these are the rescorings odg-core read for a finding of a component
// (rescorings_for_component, src/deliverydb/util.py:355-380).
func (s *Source) rescorings(ctx context.Context, components []string, fn func(*legacymodel.Entry)) error {
	// odg-core tests the name for truth: an empty one is no name either.
	condition, args := `(component_name IS NULL OR component_name = '')`, []any{}
	if len(components) > 0 {
		condition, args = `component_name = ANY($1::text[])`, []any{components}
	}
	rows, err := s.conn.Query(ctx, `
SELECT `+entryColumns+`
FROM artefact_metadata
WHERE `+string(selectRescorings)+` AND `+condition+`
ORDER BY id`, args...)
	if err != nil {
		return fmt.Errorf("reading the rescorings of the legacy %s: %w", s.Name(), err)
	}
	defer rows.Close()
	for rows.Next() {
		entry, err := scanEntry(rows)
		if err != nil {
			return fmt.Errorf("reading the rescorings of the legacy %s: %w", s.Name(), err)
		}
		fn(&entry)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("reading the rescorings of the legacy %s: %w", s.Name(), err)
	}
	return nil
}
