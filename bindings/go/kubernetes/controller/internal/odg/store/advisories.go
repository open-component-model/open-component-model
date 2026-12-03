package store

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"

	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/scan"
)

// advisoryMembers are the members of the data of a vulnerability that describe the
// advisory: what the source knows about the vulnerability itself, whatever artifact and
// package it was found in. Every other member describes the occurrence and stays with
// the finding: the package and its version, the package URL, and whatever else a source
// says about this one occurrence.
//
// The list is part of what is stored: a member that moves from one side to the other
// changes which rows hold the data of the findings written from then on, not what a
// finding reads as.
var advisoryMembers = [...]string{
	advisoryID,
	"aliases",
	"summary",
	"recommendation",
	"urls",
	"cvss_score",
	"cvss_v3_score", // the score in the findings odg-core stored, which an import brings
	"cvss",
	"severity",
	"rating_source",
}

// advisoryID is the member that names the advisory.
const advisoryID = "cve"

// SplitFinding divides the data of a finding of type t the way the store keeps it: into
// the members that are stored with the finding and those that are stored as the
// advisory the finding references, with the id of that advisory. A finding of a type
// without advisories keeps its data, and advisory is nil. Neither map is data itself
// when the finding has an advisory, and what the two hold together is exactly data: a
// member that data lacks is in neither.
//
// Reading a finding gives its data in one piece, and nothing that goes through the
// store needs this function. It is for what loads rows beside the store and has to
// load them as the store would have written them (the seed of the benchmarks).
func SplitFinding(t scan.FindingType, data map[string]any) (occurrence, advisory map[string]any, id string) {
	if t != scan.FindingTypeVulnerability {
		return data, nil, ""
	}
	id, _ = data[advisoryID].(string)
	advisory = make(map[string]any, len(advisoryMembers))
	for _, name := range advisoryMembers {
		if value, ok := data[name]; ok {
			advisory[name] = value
		}
	}
	occurrence = make(map[string]any, len(data)-len(advisory))
	for name, value := range data {
		if _, ok := advisory[name]; !ok {
			occurrence[name] = value
		}
	}
	return occurrence, advisory, id
}

// findingDataColumns are the two columns the data of the finding f is read as: what is
// stored with the finding, and the data of its advisory, NULL when it has none.
// assembleFindingData makes the one object of them that the finding was reported as.
// The advisory is a subquery, that is one probe of its primary key per finding: the
// statement reads it that one way, however many findings and advisories there are.
//
// The two are put together here and not by the database: it costs the database as much
// to make one JSON value of the two as it costs to read both.
const findingDataColumns = `f.data, (SELECT fa.data FROM advisories fa WHERE fa.id = f.advisory_ref)`

// findingDataReference are the two columns the data of the finding f is read as by a
// statement that reads a page of findings: what is stored with the finding, and the
// reference to its advisory, NULL when it has none. The advisories of the page are
// then read once each, and mostly not from the database at all (advisoryCache):
// sending the data of the advisory with every finding is most of what such a statement
// would send.
const findingDataReference = `f.data, f.advisory_ref`

// findingData is the data of the finding f as one value, for a statement that stores
// what it reads.
const findingData = `CASE WHEN f.advisory_ref IS NULL THEN f.data
	ELSE f.data || (SELECT fa.data FROM advisories fa WHERE fa.id = f.advisory_ref) END`

// assembleFindingData returns the data of a finding as it was reported, as one JSON
// object: the members that are stored with the finding, followed by those of its
// advisory. Both are objects as PostgreSQL writes them, from "{" to "}", which never
// have a member in common (SplitFinding); advisory is empty for a finding without one.
func assembleFindingData(occurrence, advisory []byte) jsontext.Value {
	const empty = len("{}")
	switch {
	case len(advisory) <= empty:
		return occurrence
	case len(occurrence) <= empty:
		return advisory
	}
	data := make([]byte, 0, len(occurrence)+len(advisory)+1)
	data = append(data, occurrence[:len(occurrence)-1]...)
	data = append(data, ", "...)
	return append(data, advisory[1:]...)
}

// assembleSharedData is assembleFindingData for an advisory whose data is shared with
// others (advisoryCache): what it returns is never that data itself, so whoever holds
// the data of a finding holds a value of its own.
func assembleSharedData(occurrence, advisory []byte) jsontext.Value {
	if len(advisory) > len("{}") && len(occurrence) <= len("{}") {
		return bytes.Clone(advisory)
	}
	return assembleFindingData(occurrence, advisory)
}

// advisoryInput is an advisory as the statement that stores advisories reads it.
type advisoryInput struct {
	// N is the index of the advisory among those of the call.
	N          int            `json:"n"`
	Datasource string         `json:"datasource"`
	AdvisoryID string         `json:"advisory_id"`
	Data       jsontext.Value `json:"data"`
}

// ensureAdvisoriesRounds bounds how often the advisories of a call are looked up. One
// round stores what is missing; a second one reads what another transaction stored
// meanwhile.
const ensureAdvisoriesRounds = 4

// splitFindings divides the data of the findings (SplitFinding), makes sure that the
// advisories are stored and returns the findings as they are stored: with the data of
// the occurrence and the reference to the advisory.
//
// An advisory is one row per datasource, id and content, shared by every finding that
// reports that content, of whatever artifact; the row is written once and never changed
// (table advisories). Advisories that are stored are found by reading, without a lock.
// Those that are missing are inserted in the order of datasource, id and content hash,
// as "insert or nothing": a transaction that brings an advisory another transaction is
// about to commit waits for that transaction and then uses its row. That is the only
// wait there is, and because every transaction inserts in the one order, and inserts
// advisories after it locked its artifacts and before any lock that follows them (see
// the package documentation on locks), two transactions never wait for each other.
func (q Queries) splitFindings(ctx context.Context, input []findingInput) ([]findingInput, error) {
	type source struct{ datasource, id string }
	var (
		stored     = make([]findingInput, len(input))
		advisories []advisoryInput
		// bySource holds the advisories so far, as indexes of them, by datasource and
		// id: an id usually has one content, and the contents are compared as they are.
		bySource = map[source][]int{}
		// advisoryOf is the advisory of each finding as an index of advisories, -1 for
		// a finding without one.
		advisoryOf = make([]int, len(input))
	)
	for i := range input {
		stored[i] = input[i]
		advisoryOf[i] = -1
		occurrence, advisory, id := SplitFinding(scan.FindingType(input[i].Type), input[i].Data)
		if advisory == nil {
			continue
		}
		stored[i].Data = occurrence
		data, err := json.Marshal(advisory, ocmruntime.JSONOptions)
		if err != nil {
			return nil, fmt.Errorf("finding %s of type %s: %w", input[i].Key, input[i].Type, err)
		}
		from := source{input[i].Datasource, id}
		n := -1
		for _, known := range bySource[from] {
			if bytes.Equal(advisories[known].Data, data) {
				n = known
				break
			}
		}
		if n < 0 {
			n = len(advisories)
			bySource[from] = append(bySource[from], n)
			advisories = append(advisories, advisoryInput{N: n, Datasource: from.datasource, AdvisoryID: id, Data: data})
		}
		advisoryOf[i] = n
	}
	if len(advisories) == 0 {
		return stored, nil
	}
	ids, err := q.ensureAdvisories(ctx, advisories)
	if err != nil {
		return nil, err
	}
	for i, n := range advisoryOf {
		if n >= 0 {
			stored[i].AdvisoryRef = &ids[n]
		}
	}
	return stored, nil
}

// ensureAdvisories returns the ids of the rows of the advisories, in their order, and
// stores those that are not stored yet. See splitFindings.
func (q Queries) ensureAdvisories(ctx context.Context, advisories []advisoryInput) ([]int64, error) {
	// missing are the advisories whose row is not known yet.
	missing := slices.Clone(advisories)
	ids := make([]int64, len(advisories))
	for round := 0; len(missing) > 0; round++ {
		if round == ensureAdvisoriesRounds {
			return nil, errors.New("storing advisories: an advisory is neither stored nor to be stored")
		}
		document, err := json.Marshal(missing, ocmruntime.JSONOptions)
		if err != nil {
			return nil, fmt.Errorf("storing advisories: %w", err)
		}
		// The rows that are stored are looked up with one probe of the unique index per
		// advisory: written as a subquery, the statement has that one way to run, however
		// many advisories the planner expects and whatever it knows of the table.
		//
		// An advisory that another transaction stores at the same time is in neither
		// part of the result: this statement did not see the row and did not insert
		// one. The other transaction has committed by the time the statement returns,
		// so the next round reads its row.
		rows, err := q.db.Query(ctx, `
WITH input AS MATERIALIZED (
	SELECT i.n, i.datasource, i.advisory_id, i.data, advisory_content_hash(i.data) AS content_hash
	FROM jsonb_to_recordset($1::jsonb) AS i(n int, datasource text, advisory_id text, data jsonb)
), known AS MATERIALIZED (
	SELECT i.n, i.datasource, i.advisory_id, i.data, i.content_hash,
	       (SELECT a.id FROM advisories a
	        WHERE a.datasource = i.datasource AND a.advisory_id = i.advisory_id AND a.content_hash = i.content_hash) AS id
	FROM input i
), added AS (
	INSERT INTO advisories (datasource, advisory_id, data)
	SELECT k.datasource, k.advisory_id, k.data
	FROM known k
	WHERE k.id IS NULL
	ORDER BY k.datasource, k.advisory_id, k.content_hash
	ON CONFLICT (datasource, advisory_id, content_hash) DO NOTHING
	RETURNING id, datasource, advisory_id, content_hash
)
SELECT k.n, k.id FROM known k WHERE k.id IS NOT NULL
UNION ALL
SELECT k.n, d.id
FROM added d
JOIN known k ON k.datasource = d.datasource AND k.advisory_id = d.advisory_id AND k.content_hash = d.content_hash`, document)
		if err != nil {
			return nil, fmt.Errorf("storing advisories: %w", err)
		}
		var (
			n  int
			id int64
		)
		if _, err := pgx.ForEachRow(rows, []any{&n, &id}, func() error {
			ids[n] = id
			return nil
		}); err != nil {
			return nil, fmt.Errorf("storing advisories: %w", err)
		}
		missing = slices.DeleteFunc(missing, func(a advisoryInput) bool { return ids[a.N] != 0 })
	}
	return ids, nil
}
