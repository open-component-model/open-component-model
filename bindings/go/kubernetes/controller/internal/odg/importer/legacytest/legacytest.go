// Package legacytest gives tests a database as odg-core has it: the table
// artefact_metadata, created with the statements of testdata/artefact_metadata.sql, on
// the PostgreSQL server of the test binary (store/storetest), and rows to put into it.
package legacytest

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"testing"
	"time"

	_ "embed"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store/storetest"
	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/scan"
)

//go:embed testdata/artefact_metadata.sql
var schema string

// DB is a legacy database of one test.
type DB struct {
	// Config is how to connect to it.
	Config store.ConnConfig
	// Pool is a connection pool to it.
	Pool *pgxpool.Pool
}

// New returns a legacy database of its own for the test, with an empty table
// artefact_metadata. It is removed when the test ends. The test is skipped in -short
// mode.
func New(tb testing.TB) *DB {
	tb.Helper()
	cfg := storetest.NewEmpty(tb)
	pool, err := storetest.OpenPool(tb.Context(), cfg, 4)
	if err != nil {
		tb.Fatalf("connecting to the legacy database of the test: %v", err)
	}
	tb.Cleanup(pool.Close)
	if _, err := pool.Exec(tb.Context(), schema); err != nil {
		tb.Fatalf("creating the legacy schema: %v", err)
	}
	return &DB{Config: cfg, Pool: pool}
}

// URL returns the URL of the database: with its login, or without, as the URL of a job
// is that gets the login from its credentials.
func (db *DB) URL(withLogin bool) string {
	u := url.URL{
		Scheme:   "postgres",
		Host:     net.JoinHostPort(db.Config.Host, strconv.Itoa(db.Config.Port)),
		Path:     "/" + db.Config.Database,
		RawQuery: "sslmode=" + db.Config.SSLMode,
	}
	if withLogin {
		u.User = url.UserPassword(db.Config.User, db.Config.Password)
	}
	return u.String()
}

// Row is a row of artefact_metadata as a test writes it. An empty text is NULL in the
// table.
type Row struct {
	// ID is the primary key; empty, it is derived from the row.
	ID         string
	Type       string
	Datasource string

	ComponentName    string
	ComponentVersion string
	ArtefactKind     string
	ArtefactName     string
	ArtefactVersion  string
	ArtefactType     string
	ExtraID          map[string]string

	// Data is the data of the entry, anything that marshals to JSON.
	Data any
	// CreatedAt is the creation date, UpdatedAt meta.last_update; the zero time leaves
	// them out.
	CreatedAt time.Time
	UpdatedAt time.Time
	// DiscoveryDate is the discovery date of a finding; the zero time is NULL.
	DiscoveryDate time.Time
	// AllowedProcessingTime is the column of that name, as "<seconds>s".
	AllowedProcessingTime string
}

// isoformat renders a time as datetime.isoformat() of Python does for a time without
// zone, which is what odg-core mostly wrote.
func isoformat(t time.Time) string {
	return t.UTC().Format("2006-01-02T15:04:05.000000")
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func (r *Row) columns() ([]any, error) {
	meta := map[string]any{"datasource": r.Datasource, "type": r.Type}
	if !r.CreatedAt.IsZero() {
		meta["creation_date"] = isoformat(r.CreatedAt)
	}
	if !r.UpdatedAt.IsZero() {
		meta["last_update"] = isoformat(r.UpdatedAt)
	}
	metaJSON, err := json.Marshal(meta, ocmruntime.JSONOptions)
	if err != nil {
		return nil, err
	}
	data := r.Data
	if data == nil {
		data = map[string]any{}
	}
	dataJSON, err := json.Marshal(data, ocmruntime.JSONOptions)
	if err != nil {
		return nil, err
	}
	extra := r.ExtraID
	if extra == nil {
		extra = map[string]string{}
	}
	extraJSON, err := json.Marshal(extra, ocmruntime.JSONOptions)
	if err != nil {
		return nil, err
	}
	var referenced any
	if object, ok := r.Data.(map[string]any); ok {
		if name, ok := object["referenced_type"].(string); ok {
			referenced = name
		}
	}
	id := r.ID
	if id == "" {
		sum := sha256.Sum256(fmt.Appendf(nil, "%s|%s|%s|%s|%s|%s|%s|%s|%s|%s", r.Type, r.Datasource, r.ComponentName, r.ComponentVersion,
			r.ArtefactKind, r.ArtefactName, r.ArtefactVersion, r.ArtefactType, extraJSON, dataJSON))
		id = hex.EncodeToString(sum[:16])
	}
	var created, discovered any
	if !r.CreatedAt.IsZero() {
		created = r.CreatedAt
	}
	if !r.DiscoveryDate.IsZero() {
		discovered = r.DiscoveryDate
	}
	return []any{
		id, created, nullable(r.Type), nullable(r.ComponentName), nullable(r.ComponentVersion), nullable(r.ArtefactKind),
		nullable(r.ArtefactName), nullable(r.ArtefactVersion), nullable(r.ArtefactType),
		scan.NormaliseExtraIdentity(r.ExtraID, false), string(extraJSON), string(metaJSON), string(dataJSON),
		nullable(r.Datasource), referenced, discovered, nullable(r.AllowedProcessingTime),
	}, nil
}

// Insert writes rows into the table.
func (db *DB) Insert(tb testing.TB, rows ...Row) {
	tb.Helper()
	values := make([][]any, len(rows))
	for i := range rows {
		columns, err := rows[i].columns()
		if err != nil {
			tb.Fatalf("legacy row %d: %v", i, err)
		}
		values[i] = columns
	}
	_, err := db.Pool.CopyFrom(tb.Context(), pgx.Identifier{"artefact_metadata"}, []string{
		"id", "creation_date", "type", "component_name", "component_version", "artefact_kind", "artefact_name",
		"artefact_version", "artefact_type", "artefact_extra_id_normalised", "artefact_extra_id", "meta", "data",
		"datasource", "referenced_type", "discovery_date", "allowed_processing_time",
	}, pgx.CopyFromRows(values))
	if err != nil {
		tb.Fatalf("writing %d legacy rows: %v", len(rows), err)
	}
}

// Count returns the number of rows of the table that a condition selects; an empty
// condition selects all.
func (db *DB) Count(tb testing.TB, condition string, args ...any) int {
	tb.Helper()
	statement := `SELECT count(*) FROM artefact_metadata`
	if condition != "" {
		statement += ` WHERE ` + condition
	}
	var n int
	if err := db.Pool.QueryRow(tb.Context(), statement, args...).Scan(&n); err != nil {
		tb.Fatalf("%s: %v", statement, err)
	}
	return n
}

// Mix says how many rows of which kind Synthetic made.
type Mix struct {
	Findings   int
	Rescorings int
	ScanInfos  int
	Kept       int
	Snapshots  int
	// Usages is the number of different usages the findings are about.
	Usages int
}

// Synthetic returns n rows as an installation might hold them, the oldest created at
// the given time and each a second after the one before. Of a hundred rows, 85 are
// vulnerability findings (each a finding of its own, spread over 40 components with 3
// versions and 10 images each), 5 are rescorings of findings among them (of every
// scope), 5 are scan information, 4 are package information the service keeps as it is,
// and one is a compliance snapshot.
func Synthetic(n int, oldest time.Time) ([]Row, Mix) {
	var mix Mix
	rows := make([]Row, 0, n)
	severities := []string{"LOW", "MEDIUM", "HIGH", "CRITICAL"}
	scores := []float64{2.0, 5.0, 7.5, 9.8}
	usages := map[string]struct{}{}
	usage := func(i int) Row {
		version := "1." + strconv.Itoa(i%3)
		return Row{
			ComponentName: "example.org/c" + strconv.Itoa(i%40), ComponentVersion: version, ArtefactKind: "resource",
			ArtefactName: "img" + strconv.Itoa(i%10), ArtefactVersion: version, ArtefactType: "ociImage",
		}
	}
	for i := 1; i <= n; i++ {
		row := usage(i)
		row.CreatedAt = oldest.Add(time.Duration(i) * time.Second)
		row.UpdatedAt = row.CreatedAt.Add(time.Hour)
		sum := sha256.Sum256([]byte("row " + strconv.Itoa(i)))
		row.ID = hex.EncodeToString(sum[:16])
		switch slot := i % 100; {
		case slot < 85:
			mix.Findings++
			usages[row.ComponentName+"|"+row.ComponentVersion+"|"+row.ArtefactName] = struct{}{}
			row.Type, row.Datasource = "finding/vulnerability", "bdba"
			row.Data = map[string]any{
				"severity": severities[i%4], "package_name": "pkg" + strconv.Itoa(i%97), "package_version": "1.0",
				"cve": "CVE-2024-" + strconv.Itoa(i), "cvss_score": scores[i%4], "urls": []string{},
			}
			row.DiscoveryDate = row.CreatedAt.Truncate(24 * time.Hour)
			row.AllowedProcessingTime = "2592000s"
		case slot < 90:
			mix.Rescorings++
			// About the first finding of this hundred, in its usage or wider.
			about := i - slot
			if about == 0 {
				about = 1
			}
			row = usage(about)
			row.ID, row.CreatedAt = hex.EncodeToString(sum[:16]), oldest.Add(time.Duration(i)*time.Second)
			row.Type, row.Datasource = "rescorings", "delivery-dashboard"
			switch slot {
			case 85, 89:
				row = Row{ID: row.ID, CreatedAt: row.CreatedAt, Type: row.Type, Datasource: row.Datasource}
			case 86:
				row.ComponentVersion, row.ArtefactKind, row.ArtefactName, row.ArtefactVersion, row.ArtefactType = "", "", "", "", ""
			case 87:
				row.ComponentVersion, row.ArtefactVersion = "", ""
			}
			row.Data = map[string]any{
				"finding":         map[string]any{"package_name": "pkg" + strconv.Itoa(about%97), "cve": "CVE-2024-" + strconv.Itoa(about)},
				"referenced_type": "finding/vulnerability",
				"severity":        []string{"NONE", "LOW", "MEDIUM"}[i%3],
				"user":            map[string]any{"username": "user" + strconv.Itoa(i%7), "type": "user"},
				"matching_rules":  []string{"custom-rescoring"},
				"comment":         "decision " + strconv.Itoa(i),
			}
		case slot < 95:
			mix.ScanInfos++
			row.ArtefactName = "scanned" + strconv.Itoa(i)
			row.Type, row.Datasource = "meta/artefact_scan_info", "bdba"
			row.Data = map[string]any{"report_url": "https://bdba.example.org/products/" + strconv.Itoa(i)}
		case slot < 99:
			mix.Kept++
			row.Type, row.Datasource = "structure_info", "bdba"
			row.Data = map[string]any{
				"package_name": "pkg" + strconv.Itoa(i), "package_version": "1.0", "licenses": []any{}, "filesystem_paths": []any{},
				"base_url": "https://bdba.example.org", "report_url": "https://bdba.example.org/products/1", "product_id": 1, "group_id": 1,
			}
		default:
			mix.Snapshots++
			row.Type, row.Datasource = "compliance/snapshots", "artefact-enumerator"
			row.Data = map[string]any{"state": []any{}}
		}
		rows = append(rows, row)
	}
	mix.Usages = len(usages)
	return rows, mix
}
