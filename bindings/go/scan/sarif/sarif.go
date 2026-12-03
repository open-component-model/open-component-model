package sarif

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"

	"ocm.software/open-component-model/bindings/go/runtime"
)

const (
	// Version is the version of SARIF this package reads and writes.
	Version = "2.1.0"
	// SchemaURI names the JSON schema of that version.
	SchemaURI = "https://docs.oasis-open.org/sarif/sarif/v2.1.0/errata01/os/schemas/sarif-schema-2.1.0.json"
)

// The levels of a result (SARIF "level"): how serious a failure is.
const (
	LevelError   = "error"
	LevelWarning = "warning"
	LevelNote    = "note"
	// LevelNone is the level of a result that is no failure: its kind is not KindFail.
	LevelNone = "none"
)

// The kinds of a result (SARIF "kind").
const (
	// KindFail is a problem that was found. It is the kind of a result that names none.
	KindFail = "fail"
	// KindPass says that a rule was evaluated and no problem was found.
	KindPass = "pass"
	// KindNotApplicable says that a rule does not apply to what was analysed.
	KindNotApplicable = "notApplicable"
	// KindInformational is something a tool reports without calling it a problem.
	KindInformational = "informational"
	// KindOpen and KindReview are results a tool could not decide about.
	KindOpen   = "open"
	KindReview = "review"
)

// What a suppression says (SARIF "kind" and "status" of a suppression).
const (
	// SuppressionInSource is a suppression written into what was analysed.
	SuppressionInSource = "inSource"
	// SuppressionExternal is a suppression kept anywhere else.
	SuppressionExternal = "external"
	// SuppressionAccepted is the status of a suppression that is in force. It is the
	// status of a suppression that names none.
	SuppressionAccepted = "accepted"
	// SuppressionUnderReview and SuppressionRejected are the statuses of suppressions
	// that are not in force.
	SuppressionUnderReview = "underReview"
	SuppressionRejected    = "rejected"
)

// SecuritySeverity is the name of the property of a rule that code scanning services
// read the severity of a security result from: a score from 0.0 to 10.0 as a string.
const SecuritySeverity = "security-severity"

// Log is a SARIF log: the results of one or more runs of analysis tools.
type Log struct {
	// Schema names the JSON schema of the log.
	Schema string `json:"$schema,omitempty"`
	// Version is the SARIF version, Version for every log of this package.
	Version string `json:"version"`
	// Runs are the runs.
	Runs []Run `json:"runs"`
}

// Run is one run of one analysis tool.
type Run struct {
	// Tool is the tool that ran.
	Tool Tool `json:"tool"`
	// Invocations say how the run went.
	Invocations []Invocation `json:"invocations,omitempty"`
	// Results are what the tool found.
	Results []Result `json:"results"`
	// Properties are properties of the run.
	Properties map[string]any `json:"properties,omitempty"`
}

// Tool is an analysis tool.
type Tool struct {
	// Driver is the tool itself.
	Driver ToolComponent `json:"driver"`
}

// ToolComponent describes a tool.
type ToolComponent struct {
	// Name is the name of the tool.
	Name string `json:"name"`
	// Version is its version, "" when unknown.
	Version string `json:"version,omitempty"`
	// InformationURI points to a description of the tool.
	InformationURI string `json:"informationUri,omitempty"`
	// Rules are the rules its results refer to.
	Rules []Rule `json:"rules,omitempty"`
}

// Rule (SARIF "reportingDescriptor") describes one kind of problem a tool looks for.
type Rule struct {
	// ID identifies the rule within its tool.
	ID string `json:"id"`
	// Name is a name of the rule that is easier to read than its id.
	Name string `json:"name,omitempty"`
	// ShortDescription says in a sentence what the rule is about.
	ShortDescription *Message `json:"shortDescription,omitempty"`
	// FullDescription describes the rule.
	FullDescription *Message `json:"fullDescription,omitempty"`
	// HelpURI points to documentation of the rule.
	HelpURI string `json:"helpUri,omitempty"`
	// Help is documentation of the rule: what to do about a result.
	Help *Message `json:"help,omitempty"`
	// DefaultConfiguration says how results of the rule are reported by default.
	DefaultConfiguration *Configuration `json:"defaultConfiguration,omitempty"`
	// Properties are properties of the rule, among them SecuritySeverity.
	Properties map[string]any `json:"properties,omitempty"`
}

// Configuration is the configuration of a rule.
type Configuration struct {
	// Level is the level results of the rule have unless they say otherwise.
	Level string `json:"level,omitempty"`
}

// Message is a text for people.
type Message struct {
	// Text is the plain text.
	Text string `json:"text,omitempty"`
	// Markdown is the same text formatted.
	Markdown string `json:"markdown,omitempty"`
	// ID names a message of the rule instead of giving the text.
	ID string `json:"id,omitempty"`
}

// Result is one finding of a run.
type Result struct {
	// RuleID is the id of the rule the result is about.
	RuleID string `json:"ruleId,omitempty"`
	// RuleIndex is the index of that rule in the rules of the tool, nil when not given.
	RuleIndex *int `json:"ruleIndex,omitempty"`
	// Kind is the kind of result, "" for KindFail.
	Kind string `json:"kind,omitempty"`
	// Level is the level of a failure, "" for the default of the rule.
	Level string `json:"level,omitempty"`
	// Message describes the result.
	Message Message `json:"message"`
	// Locations are where the problem was found.
	Locations []Location `json:"locations,omitempty"`
	// PartialFingerprints are values that, together, tell whether two results of
	// different runs are the same.
	PartialFingerprints map[string]string `json:"partialFingerprints,omitempty"`
	// Fingerprints are values each of which identifies the result across runs.
	Fingerprints map[string]string `json:"fingerprints,omitempty"`
	// Suppressions say that, and why, the result is not to be acted on.
	Suppressions []Suppression `json:"suppressions,omitempty"`
	// Properties are properties of the result.
	Properties map[string]any `json:"properties,omitempty"`
}

// Location is a place a result is about.
type Location struct {
	// PhysicalLocation names an artifact and a region of it.
	PhysicalLocation *PhysicalLocation `json:"physicalLocation,omitempty"`
	// LogicalLocations name the place by what it is, for example a function.
	LogicalLocations []LogicalLocation `json:"logicalLocations,omitempty"`
}

// PhysicalLocation is a region of an artifact.
type PhysicalLocation struct {
	// ArtifactLocation names the artifact.
	ArtifactLocation ArtifactLocation `json:"artifactLocation"`
	// Region is the part of the artifact, nil for the artifact as a whole.
	Region *Region `json:"region,omitempty"`
}

// ArtifactLocation names an artifact.
type ArtifactLocation struct {
	// URI is the location of the artifact, usually relative to the root of what was
	// analysed.
	URI string `json:"uri,omitempty"`
	// URIBaseID names the root a relative URI is relative to.
	URIBaseID string `json:"uriBaseId,omitempty"`
	// Description says what the artifact is.
	Description *Message `json:"description,omitempty"`
}

// Region is a part of a text artifact. Lines and columns count from 1; 0 leaves a
// member out.
type Region struct {
	StartLine   int `json:"startLine,omitzero"`
	StartColumn int `json:"startColumn,omitzero"`
	EndLine     int `json:"endLine,omitzero"`
	EndColumn   int `json:"endColumn,omitzero"`
}

// LogicalLocation names a place by what it is.
type LogicalLocation struct {
	// Name is the name of the place within what contains it.
	Name string `json:"name,omitempty"`
	// FullyQualifiedName is its full name.
	FullyQualifiedName string `json:"fullyQualifiedName,omitempty"`
	// Kind says what the place is, for example "function" or "resource".
	Kind string `json:"kind,omitempty"`
}

// Suppression says that a result is not to be acted on.
type Suppression struct {
	// Kind is SuppressionInSource or SuppressionExternal.
	Kind string `json:"kind"`
	// Status is whether the suppression is in force, "" for SuppressionAccepted.
	Status string `json:"status,omitempty"`
	// Justification explains the suppression.
	Justification string `json:"justification,omitempty"`
}

// Invocation says how a run went.
type Invocation struct {
	// ExecutionSuccessful says whether the tool did all it was asked to do.
	ExecutionSuccessful bool `json:"executionSuccessful"`
	// StartTimeUTC and EndTimeUTC are when the run started and ended, as RFC 3339
	// instants; "" when unknown.
	StartTimeUTC string `json:"startTimeUtc,omitempty"`
	EndTimeUTC   string `json:"endTimeUtc,omitempty"`
	// ToolExecutionNotifications are what the tool has to say about the run itself,
	// for example what it could not analyse.
	ToolExecutionNotifications []Notification `json:"toolExecutionNotifications,omitempty"`
}

// Notification is something a tool says about its run.
type Notification struct {
	// Level is LevelError, LevelWarning or LevelNote.
	Level string `json:"level,omitempty"`
	// Message is what it says.
	Message Message `json:"message"`
	// Locations are what the notification is about.
	Locations []Location `json:"locations,omitempty"`
	// Properties are properties of the notification.
	Properties map[string]any `json:"properties,omitempty"`
}

// ErrNotSARIF is matched by the error of Read for a JSON document that is no SARIF log
// of the version this package reads.
var ErrNotSARIF = errors.New("not a SARIF " + Version + " log")

// Read reads a SARIF log. What this package has no member for is left out.
func Read(r io.Reader) (*Log, error) {
	data, err := io.ReadAll(r)
	if err != nil {
		return nil, fmt.Errorf("failed to read the SARIF log: %w", err)
	}
	if jsontext.Value(data).Kind() != jsontext.KindBeginObject {
		return nil, fmt.Errorf("%w: not a JSON object", ErrNotSARIF)
	}
	var log Log
	if err := json.Unmarshal(data, &log); err != nil {
		return nil, fmt.Errorf("failed to decode the SARIF log: %w", err)
	}
	if log.Version != Version {
		return nil, fmt.Errorf("%w: its version is %q", ErrNotSARIF, log.Version)
	}
	for i := range log.Runs {
		if log.Runs[i].Tool.Driver.Name == "" {
			return nil, fmt.Errorf("invalid SARIF log: runs[%d] names no tool", i)
		}
	}
	return &log, nil
}

// Write writes the log as JSON, indented and with a trailing newline. The output is the
// same for the same log. A log without Version or Schema is written with the ones of
// this package, and runs without results with an empty list of them: a run whose
// results are missing would say that it did not look for any.
func (l *Log) Write(w io.Writer) error {
	if l == nil {
		return errors.New("no SARIF log to write")
	}
	written := *l
	if written.Version == "" {
		written.Version = Version
	}
	if written.Schema == "" {
		written.Schema = SchemaURI
	}
	written.Runs = make([]Run, len(l.Runs))
	for i, run := range l.Runs {
		if run.Tool.Driver.Name == "" {
			return fmt.Errorf("invalid SARIF log: runs[%d] names no tool", i)
		}
		if run.Results == nil {
			run.Results = []Result{}
		}
		written.Runs[i] = run
	}
	data, err := json.Marshal(written, runtime.JSONOptions, jsontext.WithIndent("  "))
	if err != nil {
		return fmt.Errorf("failed to encode the SARIF log: %w", err)
	}
	_, err = w.Write(append(data, '\n'))
	return err
}
