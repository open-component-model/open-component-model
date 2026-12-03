package blackduck

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"ocm.software/open-component-model/bindings/go/scan"
)

const spanWrite = "blackduck.write_assessments"

// held is the remediation Black Duck holds for one origin of a component version.
type held struct {
	url             string
	status, comment string
}

// WriteAssessments sets the remediation of vulnerabilities of the artifact with the
// digest of resource: the version of the project that is named by that digest. It
// implements [scan.AssessmentWriter].
//
// A decision is about the vulnerable component a scan reported as the finding with the
// same package_name, package_version and cve: the name of the component, its version
// ("unknown" for a component Black Duck gives no version for) and the id Black Duck
// lists the vulnerability under. A component version that is in the BOM with several
// origins has a remediation per origin; all of them are set.
//
//   - The status is written as it is; Black Duck decides whether it knows it. An empty
//     status, and [StatusNew], reset the remediation to "new".
//   - The comment is cut at its end to [MaxRemediationComment] characters.
//   - With a status the scanner is configured a justification for ([WithJustifications])
//     that justification is sent.
//
// Black Duck is read before it is written: a decision whose status and comment it holds
// already is answered [scan.AssessmentUnchanged] and writes nothing. Anything else it
// holds is replaced, also what a person set there since the last write: whether a
// decision is to be written again is the caller's to say, the scanner keeps no history.
// A decision about a vulnerability the version does not list, about a version Black
// Duck does not have, or about something that is no vulnerability is answered
// [scan.AssessmentNotFound]; a write Black Duck refuses [scan.AssessmentFailed] with
// what Black Duck said.
//
// The error matches [scan.ErrUnsupported] for a resource without a sha256 digest,
// [ErrNotReady] while the scanner is not connected and when Black Duck refuses the API
// token, and [scan.ErrBusy] when Black Duck turns requests away for longer than the
// call can wait.
func (s *Scanner) WriteAssessments(ctx context.Context, resource scan.Resource, decisions []scan.AssessmentDecision) (results []scan.AssessmentResult, err error) {
	hex, ok := digestHex(resource.Digest)
	if !ok {
		return nil, fmt.Errorf("%w: digest %q of the resource: black duck keeps an artifact by its sha256 digest", scan.ErrUnsupported, resource.Digest)
	}
	if _, err := s.ready(); err != nil {
		return nil, err
	}
	results = make([]scan.AssessmentResult, len(decisions))
	if len(decisions) == 0 {
		return results, nil
	}

	ctx, span := otel.Tracer(scan.TracerName).Start(ctx, spanWrite, trace.WithAttributes(
		attribute.String("blackduck.project", s.project),
		attribute.String("blackduck.version", hex),
		attribute.Int("blackduck.decisions", len(decisions)),
	))
	defer func() {
		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		}
		span.End()
	}()
	failed := func(err error) ([]scan.AssessmentResult, error) {
		return nil, s.failed(fmt.Errorf("blackduck: %s%s: %w", digestAlgorithm, hex, err))
	}

	versionURL, found, err := s.client.FindVersion(ctx, s.project, hex)
	if err != nil {
		return failed(err)
	}
	if !found {
		for i := range results {
			results[i] = scan.AssessmentResult{Outcome: scan.AssessmentNotFound, Message: "black duck holds no version of the project for the artifact"}
		}
		return results, nil
	}
	remediations, err := s.remediations(ctx, versionURL)
	if err != nil {
		return failed(err)
	}
	for i := range decisions {
		if results[i], err = s.write(ctx, remediations, &decisions[i]); err != nil {
			return failed(err)
		}
	}
	return results, nil
}

// remediations reads the remediations Black Duck holds for the vulnerable components of
// a project version, by the key of the finding each of them is reported as.
func (s *Scanner) remediations(ctx context.Context, versionURL string) (map[string][]*held, error) {
	remediations := map[string][]*held{}
	for component, err := range s.client.VulnerableComponents(ctx, versionURL) {
		if err != nil {
			return nil, err
		}
		if component.ComponentName == "" || component.Vulnerability.Name == "" {
			// No finding is reported for it either: the scan of the version fails.
			continue
		}
		key := findingKey(&component)
		remediations[key] = append(remediations[key], &held{
			url:     component.RemediationURL,
			status:  component.Vulnerability.RemediationStatus,
			comment: component.Vulnerability.RemediationComment,
		})
	}
	return remediations, nil
}

// write sets what one decision asks for and says what became of it. The error is not
// nil for what ends the whole call.
func (s *Scanner) write(ctx context.Context, remediations map[string][]*held, decision *scan.AssessmentDecision) (scan.AssessmentResult, error) {
	if decision.Type != scan.FindingTypeVulnerability {
		return scan.AssessmentResult{Outcome: scan.AssessmentNotFound, Message: fmt.Sprintf("black duck holds vulnerabilities only, no %s", decision.Type)}, nil
	}
	key, err := decidedKey(decision.Data)
	if err != nil {
		return scan.AssessmentResult{Outcome: scan.AssessmentNotFound, Message: err.Error()}, nil
	}
	origins := remediations[key]
	if len(origins) == 0 {
		return scan.AssessmentResult{Outcome: scan.AssessmentNotFound, Message: "black duck lists no such vulnerable component for the artifact"}, nil
	}

	wanted := Remediation{Status: decision.Status, Comment: cutComment(decision.Comment)}
	if wanted.Status == "" {
		wanted.Status = StatusNew
	}
	wanted.Justification = s.justifications[wanted.Status]

	outcome := scan.AssessmentUnchanged
	for _, origin := range origins {
		if origin.status == wanted.Status && strings.TrimSpace(origin.comment) == wanted.Comment {
			continue
		}
		err := s.client.UpdateRemediation(ctx, origin.url, wanted)
		var refused *APIError
		switch {
		case err == nil:
		case IsNotFound(err):
			// The vulnerability left the BOM since it was listed.
			return scan.AssessmentResult{Outcome: scan.AssessmentNotFound, Message: err.Error()}, nil
		case errors.Is(err, ErrUnauthorized), errors.Is(err, scan.ErrBusy), !errors.As(err, &refused):
			// The token, a Black Duck that takes no requests, the connection or the
			// end of the call: none of them is about this decision.
			return scan.AssessmentResult{}, err
		default:
			return scan.AssessmentResult{Outcome: scan.AssessmentFailed, Message: err.Error()}, nil
		}
		// A second decision about the same finding sees what the first one wrote.
		origin.status, origin.comment = wanted.Status, wanted.Comment
		outcome = scan.AssessmentWritten
	}
	return scan.AssessmentResult{Outcome: outcome}, nil
}

// decidedKey returns the key of the finding the data of a decision names: the one of
// the vulnerability with its package_name, package_version and cve.
func decidedKey(data jsontext.Value) (string, error) {
	var named struct {
		PackageName    string `json:"package_name"`
		PackageVersion string `json:"package_version"`
		CVE            string `json:"cve"`
	}
	if err := json.Unmarshal(data, &named, lenient); err != nil {
		return "", fmt.Errorf("the data of the finding cannot be read: %w", err)
	}
	if named.PackageName == "" || named.PackageVersion == "" || named.CVE == "" {
		return "", errors.New("the data of the finding lacks package_name, package_version or cve: it names no vulnerable component")
	}
	return scan.VulnerabilityFinding{PackageName: named.PackageName, PackageVersion: named.PackageVersion, CVE: named.CVE}.Key(), nil
}

// cutComment returns a comment as it is written: without white space around it and cut
// at its end to [MaxRemediationComment] characters.
func cutComment(comment string) string {
	comment = strings.TrimSpace(comment)
	count := 0
	for i := range comment {
		if count == MaxRemediationComment {
			return strings.TrimSpace(comment[:i])
		}
		count++
	}
	return comment
}
