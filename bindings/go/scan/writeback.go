package scan

import (
	"context"
	"encoding/json/jsontext"
)

// WrittenAssessmentPrefix starts the comment of every assessment a caller writes to the
// source of a finding through an AssessmentWriter. It is how such a state is told from
// one a person set at the source when it is read back: a scanner reports a
// SourceAssessment whose comment starts with it as Automated.
const WrittenAssessmentPrefix = "[ODG]"

// AssessmentDecision is the triage state a caller wants the source of one finding to
// hold.
type AssessmentDecision struct {
	// Type is the type of the finding.
	Type FindingType
	// Data is the data of the finding as a JSON object: that of a finding the scanner
	// reported for the artifact, as far as the caller kept it. The members that identify
	// the finding among those of its type (for a vulnerability package_name,
	// package_version and cve) are as the scanner reported them; other members may be
	// missing or be in another form.
	Data jsontext.Value
	// Status is the status the source is to hold, a literal of the source. Empty, or the
	// literal the source uses for a finding nobody decided about, resets the finding to
	// that undecided state.
	Status string
	// Comment is the comment the source is to hold with the status. It starts with
	// WrittenAssessmentPrefix. A scanner cuts it to what its source takes, at its end.
	Comment string
}

// AssessmentOutcome says what became of one AssessmentDecision.
type AssessmentOutcome string

const (
	// AssessmentWritten: the source now holds the status and the comment.
	AssessmentWritten AssessmentOutcome = "written"
	// AssessmentUnchanged: the source held the status and the comment already.
	AssessmentUnchanged AssessmentOutcome = "unchanged"
	// AssessmentNotFound: the source holds no such finding for the artifact (any more).
	// Nothing was written, and writing again changes nothing.
	AssessmentNotFound AssessmentOutcome = "not_found"
	// AssessmentFailed: the source did not take the write. Writing again may succeed.
	AssessmentFailed AssessmentOutcome = "failed"
)

// Valid reports whether o is one of the defined outcomes.
func (o AssessmentOutcome) Valid() bool {
	switch o {
	case AssessmentWritten, AssessmentUnchanged, AssessmentNotFound, AssessmentFailed:
		return true
	default:
		return false
	}
}

// AssessmentResult is what became of one AssessmentDecision.
type AssessmentResult struct {
	// Outcome is what happened.
	Outcome AssessmentOutcome
	// Message says why a decision was not written. Empty for AssessmentWritten and
	// AssessmentUnchanged.
	Message string
}

// AssessmentWriter is implemented by scanners whose source keeps a triage state of its
// own per finding (what a scan reports as SourceAssessment) and that can set it: triage
// decisions made elsewhere are written back to the source through it. Such a scanner
// declares Capabilities.Writeback.
type AssessmentWriter interface {
	// WriteAssessments sets the triage state of findings of one artifact at the source.
	//
	// resource names the artifact by its Digest, the one scans of it were requested
	// with; everything else of it is context and may be empty. The results are one per
	// decision, in the order of the decisions: a finding the source does not hold
	// (AssessmentNotFound) and a write the source refused (AssessmentFailed) are results,
	// not errors. Writing is idempotent: a decision the source already holds is
	// AssessmentUnchanged. The next scan of the artifact reports a status that was
	// written as the Assessment of the finding.
	//
	// The error matches ErrUnsupported for an artifact the scanner cannot write for (it
	// has no digest), ErrBusy when the scanner or its source cannot take the request
	// right now, and ErrNotReady when it has stopped being ready. After an error the
	// caller does not know which decisions were written; writing them again is safe.
	WriteAssessments(ctx context.Context, resource Resource, decisions []AssessmentDecision) ([]AssessmentResult, error)
}
