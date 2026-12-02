package importer

import (
	"fmt"
	"io"
	"maps"
	"slices"
	"text/tabwriter"
	"time"
)

// Reasons the importer itself leaves a row out for, beside those of legacymodel.
const (
	// ReasonNotImported is for datatypes the service has no use for.
	ReasonNotImported = "datatype is not imported"
	// ReasonNoType is for a row without datatype.
	ReasonNoType = "no datatype"
	// ReasonDuplicate is for a rescoring that says what another one says (see the
	// package documentation).
	ReasonDuplicate = "duplicate"
	// ReasonAlreadyRecorded is for scan information that is not newer than what is
	// recorded for the artefact and the scanner.
	ReasonAlreadyRecorded = "not newer than the recorded scan"
)

// NoteWidened counts rescorings that name a component version their scope does not
// bind (legacymodel.Rescoring.Widened).
const NoteWidened = "component version not kept: the scope binds none"

// TypeCount counts the rows of one datatype.
type TypeCount struct {
	// Rows is the number of rows read, Imported how many of them were handed to the
	// service: stored, or found stored already.
	Rows     int64 `json:"rows"`
	Imported int64 `json:"imported"`
	// Skipped counts the rows that were left out, by reason.
	Skipped map[string]int64 `json:"skipped,omitempty"`
	// Notes counts what is worth knowing about imported rows.
	Notes map[string]int64 `json:"notes,omitempty"`
}

// SkippedRows is the number of rows that were left out.
func (c *TypeCount) SkippedRows() int64 {
	var n int64
	for _, count := range c.Skipped {
		n += count
	}
	return n
}

// Counts is what an import did so far. It is stored with the position of the import,
// so that an import that was interrupted reports all of it in the end.
type Counts struct {
	// Types counts the rows of the legacy table by datatype.
	Types map[string]*TypeCount `json:"types"`
	// FindingsOpened and FindingsChanged say what the imported findings did to what was
	// stored: a finding that was stored as imported is in neither.
	FindingsOpened  int64 `json:"findings_opened,omitzero"`
	FindingsChanged int64 `json:"findings_changed,omitzero"`
	// Assessed is the number of findings in their usages that were assessed after the
	// rows were in, AssessmentsChanged how many assessments that wrote, and Unassessed
	// how many could not be assessed (store.AssessResult.Kept).
	Assessed           int64 `json:"assessed,omitzero"`
	AssessmentsChanged int64 `json:"assessments_changed,omitzero"`
	Unassessed         int64 `json:"unassessed,omitzero"`
	// LegacyStates is the number of findings whose effective state in odg-core was
	// recorded, LegacyRescored how many of them had a rescoring there.
	LegacyStates   int64 `json:"legacy_states,omitzero"`
	LegacyRescored int64 `json:"legacy_rescored,omitzero"`
}

func (c *Counts) clone() Counts {
	out := *c
	out.Types = make(map[string]*TypeCount, len(c.Types))
	for name, count := range c.Types {
		copied := *count
		copied.Skipped = maps.Clone(count.Skipped)
		copied.Notes = maps.Clone(count.Notes)
		out.Types[name] = &copied
	}
	return out
}

func (c *Counts) of(datatype string) *TypeCount {
	if c.Types == nil {
		c.Types = map[string]*TypeCount{}
	}
	count := c.Types[datatype]
	if count == nil {
		count = &TypeCount{}
		c.Types[datatype] = count
	}
	return count
}

func (c *Counts) row(datatype string) { c.of(datatype).Rows++ }

func (c *Counts) imported(datatype string) { c.of(datatype).Imported++ }

func (c *Counts) skip(datatype, reason string) {
	count := c.of(datatype)
	if count.Skipped == nil {
		count.Skipped = map[string]int64{}
	}
	count.Skipped[reason]++
}

func (c *Counts) note(datatype, note string) {
	count := c.of(datatype)
	if count.Notes == nil {
		count.Notes = map[string]int64{}
	}
	count.Notes[note]++
}

// PhaseTiming says what one phase did in this run of the import.
type PhaseTiming struct {
	Phase string
	// Items is the number of rows of the legacy table (phases rows and legacy_effective)
	// or of findings in their usages (phase reassess) the phase went through.
	Items    int64
	Duration time.Duration
}

// Rate is the number of items per second.
func (t PhaseTiming) Rate() float64 {
	if t.Duration <= 0 {
		return 0
	}
	return float64(t.Items) / t.Duration.Seconds()
}

// Report is the outcome of [Run].
type Report struct {
	// Source describes the legacy database.
	Source string
	// Operation is the id of the operation of the import, 0 for a dry run.
	Operation int64
	// DryRun says that nothing was written.
	DryRun bool
	// AlreadyImported says that the source was imported before and nothing was done:
	// the counts are those of that import.
	AlreadyImported bool
	// Resumed says that the import continued one that was interrupted.
	Resumed bool
	Counts
	// Phases are the phases this run went through, in order.
	Phases []PhaseTiming
}

// Write prints the report: one line per datatype with the rows read, imported and
// skipped, below it the reasons rows were skipped for, and what the import did after
// the rows were in.
func (r *Report) Write(w io.Writer) error {
	head := "legacy import of " + r.Source
	switch {
	case r.DryRun:
		head += " (dry run: nothing was written)"
	case r.AlreadyImported:
		head = fmt.Sprintf("already imported: %s (operation %d)", r.Source, r.Operation)
	default:
		head += fmt.Sprintf(" (operation %d)", r.Operation)
	}
	if _, err := fmt.Fprintln(w, head); err != nil {
		return err
	}

	table := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	if _, err := fmt.Fprintln(table, "TYPE\tROWS\tIMPORTED\tSKIPPED"); err != nil {
		return err
	}
	var total TypeCount
	for _, datatype := range slices.Sorted(maps.Keys(r.Types)) {
		count := r.Types[datatype]
		total.Rows += count.Rows
		total.Imported += count.Imported
		skippedRows := count.SkippedRows()
		if _, err := fmt.Fprintf(table, "%s\t%d\t%d\t%d\n", datatype, count.Rows, count.Imported, skippedRows); err != nil {
			return err
		}
		for _, reason := range slices.Sorted(maps.Keys(count.Skipped)) {
			if _, err := fmt.Fprintf(table, "  skipped: %s\t\t\t%d\n", reason, count.Skipped[reason]); err != nil {
				return err
			}
		}
	}
	if _, err := fmt.Fprintf(table, "total\t%d\t%d\t%d\n", total.Rows, total.Imported, total.Rows-total.Imported); err != nil {
		return err
	}
	if err := table.Flush(); err != nil {
		return err
	}
	for _, datatype := range slices.Sorted(maps.Keys(r.Types)) {
		notes := r.Types[datatype].Notes
		for _, note := range slices.Sorted(maps.Keys(notes)) {
			if _, err := fmt.Fprintf(w, "note: %d of the imported %s: %s\n", notes[note], datatype, note); err != nil {
				return err
			}
		}
	}
	if r.DryRun {
		return nil
	}
	_, err := fmt.Fprintf(w, "findings: %d new, %d changed\n"+
		"assessed: %d finding(s) in their usages, %d assessment(s) written, %d could not be assessed\n"+
		"legacy effective state: recorded for %d finding(s), %d of them rescored in the legacy database\n",
		r.FindingsOpened, r.FindingsChanged, r.Assessed, r.AssessmentsChanged, r.Unassessed, r.LegacyStates, r.LegacyRescored)
	return err
}
