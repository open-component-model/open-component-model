package store

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"

	"github.com/jackc/pgx/v5"

	"ocm.software/open-component-model/bindings/go/scan"
)

// summaryGroup names the assessments one row of resource_summaries adds up: those of a
// usage for one finding type and datasource.
type summaryGroup struct {
	resourceID  int64
	findingType string
	datasource  string
}

// compare orders groups the way everything locks their rows: by resource, finding type
// and datasource, the texts byte by byte.
func (g summaryGroup) compare(o summaryGroup) int {
	return cmp.Or(
		cmp.Compare(g.resourceID, o.resourceID),
		cmp.Compare(g.findingType, o.findingType),
		cmp.Compare(g.datasource, o.datasource),
	)
}

// holdSummaries makes sure that every group has a row and locks all of them, in the
// order they are given, until the transaction ends. A group that has no row yet gets
// one that counts nothing. A row that exists is locked and not written: the update of
// the conflict clause applies to no row, and the clause locks every row it looks at.
const holdSummaries = `
INSERT INTO resource_summaries AS s (resource_id, type, datasource)
SELECT g.resource_id, g.type, g.datasource
FROM unnest($1::bigint[], $2::text[], $3::text[]) WITH ORDINALITY AS g(resource_id, type, datasource, position)
ORDER BY g.position
ON CONFLICT (resource_id, type, datasource) DO UPDATE SET findings = s.findings WHERE false`

// rewriteSummaries adds up the open assessments of the groups, stores the result in
// their rows and counts the revision of every row up by one. A group without open
// assessment counts nothing. The worst categorisation of a group is the one with the
// highest effective value, of several with that value the one whose id sorts first.
//
// Every row is written, also one whose counts stay as they are: the groups are those an
// assessment of which was written, and a rescoring that leaves the counts alone, another
// due date behind the earliest or another policy hash is still another assessment for
// whoever reads the findings of the usage. The revision is what tells them.
//
// The assessments are added up group by group, each from the assessments of its usage,
// and the sums are kept before they are stored in the rows: the statement has one
// way to run, whatever the planner expects of the number of groups. (A statement that
// adds up for all groups at once and joins the sums to the groups is faster by little
// and, where the planner expects a single group, adds up again for every group.)
const rewriteSummaries = `
WITH said AS MATERIALIZED (
	SELECT g.resource_id, g.type, g.datasource, n.findings, n.open,
	       COALESCE(n.worst_severity, '') AS worst_severity, COALESCE(n.worst_value, 0) AS worst_value, n.earliest_due
	FROM unnest($1::bigint[], $2::text[], $3::text[]) AS g(resource_id, type, datasource)
	CROSS JOIN LATERAL (
		SELECT count(*)::int AS findings,
		       (count(*) FILTER (WHERE a.effective_value > 0))::int AS open,
		       (array_agg(a.effective_severity ORDER BY a.effective_value DESC, a.effective_severity))[1] AS worst_severity,
		       max(a.effective_value) AS worst_value,
		       min(a.due_date) AS earliest_due
		FROM assessments a
		WHERE a.resource_id = g.resource_id AND a.type = g.type AND a.datasource = g.datasource AND a.state = 'open'
	) n
)
UPDATE resource_summaries s
SET findings = n.findings, open = n.open, worst_severity = n.worst_severity, worst_value = n.worst_value, earliest_due = n.earliest_due,
    revision = s.revision + 1
FROM said n
WHERE s.resource_id = n.resource_id AND s.type = n.type AND s.datasource = n.datasource`

// summarise brings resource_summaries up to date for the groups whose assessments the
// transaction wrote. It runs inside that transaction, after the last of those writes.
//
// The rows are not counted up and down with each assessment that changes: they are
// added up again from the assessments. That is exact whatever wrote the assessments
// meanwhile, because the rows are locked first, in one order, and read afterwards. A
// statement that follows the locks sees every assessment that was committed before it,
// and a transaction that writes assessments of the same group and has not committed
// waits for these locks before it adds up in turn, with what is committed here in view.
//
// A group whose last open assessment ended keeps its row, with zero counts: nothing is
// deleted. Every group gets a new revision (see rewriteSummaries).
func (q Queries) summarise(ctx context.Context, groups map[summaryGroup]struct{}) error {
	if len(groups) == 0 {
		return nil
	}
	sorted := slices.SortedFunc(maps.Keys(groups), summaryGroup.compare)
	var (
		resourceIDs  = make([]int64, len(sorted))
		findingTypes = make([]string, len(sorted))
		datasources  = make([]string, len(sorted))
	)
	for i, g := range sorted {
		resourceIDs[i], findingTypes[i], datasources[i] = g.resourceID, g.findingType, g.datasource
	}
	if _, err := q.db.Exec(ctx, holdSummaries, resourceIDs, findingTypes, datasources); err != nil {
		return fmt.Errorf("locking the summaries of resources: %w", err)
	}
	if _, err := q.db.Exec(ctx, rewriteSummaries, resourceIDs, findingTypes, datasources); err != nil {
		return fmt.Errorf("summarising the assessments of resources: %w", err)
	}
	return nil
}

const summaryRowColumns = `s.resource_id, s.type, s.datasource, s.findings, s.open, s.worst_severity, s.worst_value, s.earliest_due`

func scanSummaryRow(row pgx.Row) (SummaryRow, error) {
	var s SummaryRow
	err := row.Scan(&s.ResourceID, &s.Type, &s.Datasource, &s.Findings, &s.Open, &s.WorstSeverity, &s.WorstValue, &s.EarliestDue)
	return s, err
}

// summaryRows reads the summaries of the usages the condition selects, in the order of
// resource id, finding type and datasource. Rows that count nothing are left out.
func (q Queries) summaryRows(ctx context.Context, condition string, arg any) ([]SummaryRow, error) {
	rows, err := q.db.Query(ctx, `
		SELECT `+summaryRowColumns+`
		FROM resource_summaries s
		WHERE `+condition+` AND s.findings > 0
		ORDER BY s.resource_id, s.type, s.datasource`, arg)
	return collect(rows, err, scanSummaryRow)
}

// SummarisedTypes returns, per named datasource, the finding types a summary is kept
// for under that datasource, sorted: the types the datasource ever had an assessed
// finding of, in any usage of any tenant. A datasource nothing is kept for has no
// entry. A type stays once it is there: the summary of a group whose last open
// assessment ended is kept, counting nothing.
//
// It reads the summaries and no finding: one row per usage, finding type and
// datasource. That is still every usage, so it is a read for a caller that keeps the
// answer for a while, not one per request.
func (q Queries) SummarisedTypes(ctx context.Context, datasources []string) (map[string][]scan.FindingType, error) {
	types := map[string][]scan.FindingType{}
	if len(datasources) == 0 {
		return types, nil
	}
	rows, err := q.db.Query(ctx, `
		SELECT s.datasource, s.type
		FROM resource_summaries s
		WHERE s.datasource = ANY($1)
		GROUP BY s.datasource, s.type
		ORDER BY s.datasource, s.type`, datasources)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var (
			datasource  string
			findingType scan.FindingType
		)
		if err := rows.Scan(&datasource, &findingType); err != nil {
			return nil, err
		}
		types[datasource] = append(types[datasource], findingType)
	}
	return types, rows.Err()
}
