package scantest

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/scan"
)

// fakeDecided is the status of the fake source that says a finding is decided; its
// status for a finding nobody decided about is "NEW".
const fakeDecided = "NOT_AFFECTED"

// writingScanner is a fakeScanner whose source keeps a triage state per finding of an
// artifact that can be written. Each fault makes it break the contract in one way.
type writingScanner struct {
	fakeScanner

	mu sync.Mutex
	// known are the findings the source holds per digest, states what was written for
	// them: both by finding (see sourceKey).
	known  map[string]map[string]struct{}
	states map[string]map[string]scan.SourceAssessment

	silent          bool // does not declare write-back
	forgets         bool // the next scan does not report what was written
	rewrites        bool // a decision the source holds already is answered written
	findsEverything bool // a decision for a finding the source does not hold is answered written
	asAPerson       bool // what was written is reported as set by a person
	keepsOnReset    bool // a reset leaves the status
	anyArtifact     bool // writes for an artifact without digest
}

func (s *writingScanner) Capabilities(ctx context.Context) (scan.Capabilities, error) {
	declared, err := s.fakeScanner.Capabilities(ctx)
	declared.Writeback = !s.silent
	return declared, err
}

// sourceKey is what the fake source knows a finding by: the type and the key of a
// vulnerability, the type and the canonical data of any other finding.
func sourceKey(findingType scan.FindingType, data jsontext.Value) (string, error) {
	if findingType == scan.FindingTypeVulnerability {
		var vulnerability scan.VulnerabilityFinding
		if err := json.Unmarshal(data, &vulnerability); err != nil {
			return "", err
		}
		return string(findingType) + "|" + vulnerability.Key(), nil
	}
	canonical := data.Clone()
	if err := canonical.Canonicalize(); err != nil {
		return "", err
	}
	return string(findingType) + "|" + string(canonical), nil
}

func (s *writingScanner) Scan(ctx context.Context, req scan.Request) (*scan.Report, error) {
	report, err := s.fakeScanner.Scan(ctx, req)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.known == nil {
		s.known, s.states = map[string]map[string]struct{}{}, map[string]map[string]scan.SourceAssessment{}
	}
	known := map[string]struct{}{}
	states := s.states[req.Resource.Digest]
	state := func(key string, assessment **scan.SourceAssessment) {
		known[key] = struct{}{}
		if written, ok := states[key]; ok && !s.forgets {
			*assessment = &written
		}
	}
	for i := range report.Results {
		result := &report.Results[i]
		for j := range result.Vulnerabilities {
			vulnerability := &result.Vulnerabilities[j]
			state(string(scan.FindingTypeVulnerability)+"|"+vulnerability.Key(), &vulnerability.Assessment)
		}
		for j := range result.Other {
			key, err := sourceKey(result.Other[j].Type, result.Other[j].Data)
			if err != nil {
				return nil, err
			}
			state(key, &result.Other[j].Assessment)
		}
	}
	s.known[req.Resource.Digest] = known
	return report, nil
}

func (s *writingScanner) WriteAssessments(_ context.Context, resource scan.Resource, decisions []scan.AssessmentDecision) ([]scan.AssessmentResult, error) {
	if resource.Digest == "" && !s.anyArtifact {
		return nil, fmt.Errorf("%w: the artifact has no digest", scan.ErrUnsupported)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.states[resource.Digest] == nil {
		if s.states == nil {
			s.states = map[string]map[string]scan.SourceAssessment{}
		}
		s.states[resource.Digest] = map[string]scan.SourceAssessment{}
	}
	states := s.states[resource.Digest]
	results := make([]scan.AssessmentResult, len(decisions))
	for i, decision := range decisions {
		key, err := sourceKey(decision.Type, decision.Data)
		if err != nil {
			results[i] = scan.AssessmentResult{Outcome: scan.AssessmentFailed, Message: err.Error()}
			continue
		}
		if _, ok := s.known[resource.Digest][key]; !ok && !s.findsEverything {
			results[i] = scan.AssessmentResult{Outcome: scan.AssessmentNotFound, Message: "the source holds no such finding"}
			continue
		}
		held, decided := states[key]
		reset := decision.Status == "" || decision.Status == "NEW"
		switch {
		case s.rewrites:
		case reset && !decided, !reset && decided && held.Status == decision.Status && held.Comment == decision.Comment:
			results[i].Outcome = scan.AssessmentUnchanged
			continue
		}
		results[i].Outcome = scan.AssessmentWritten
		switch {
		case reset && s.keepsOnReset:
		case reset:
			delete(states, key)
		default:
			states[key] = scan.SourceAssessment{
				Status:    decision.Status,
				Comment:   decision.Comment,
				Automated: strings.HasPrefix(decision.Comment, scan.WrittenAssessmentPrefix) && !s.asAPerson,
				UpdatedAt: time.Now(),
			}
		}
	}
	return results, nil
}

func TestRunWriterPassesForAConformingWriter(t *testing.T) {
	for name, unattributed := range map[string]bool{"that attributes findings to platforms": false, "that cannot": true} {
		t.Run(name, func(t *testing.T) {
			newScanner := func(t *testing.T) scan.Scanner {
				t.Helper()
				return &writingScanner{fakeScanner: fakeScanner{tempDir: t.TempDir(), unattributed: unattributed}}
			}
			Run(t, newScanner, NewFixtures(t))
			RunWriter(t, newScanner, NewFixtures(t), Writeback{Status: fakeDecided})
		})
	}
}

// TestWriterChecksFail shows that every check of the writer suite fails for a scanner
// that breaks the rule the check stands for, and passes for one that keeps it.
func TestWriterChecksFail(t *testing.T) {
	fixtures := NewFixtures(t)
	writeback := Writeback{Status: fakeDecided}
	written := func(t testingT, s scan.Scanner) {
		checkWriteback(t, s, s.(scan.AssessmentWriter), fixtures, writeback)
	}
	tests := []struct {
		name    string
		faulty  func(s *writingScanner)
		check   func(t testingT, s scan.Scanner)
		wantMsg string
	}{
		{
			name:    "a writer that does not declare write-back",
			faulty:  func(s *writingScanner) { s.silent = true },
			check:   checkWriterCapabilities,
			wantMsg: "declares it in its capabilities",
		},
		{
			name:    "the next scan does not report what was written",
			faulty:  func(s *writingScanner) { s.forgets = true },
			check:   written,
			wantMsg: "the scan after a write reports the written status",
		},
		{
			name:    "what was written is reported as the decision of a person",
			faulty:  func(s *writingScanner) { s.asAPerson = true },
			check:   written,
			wantMsg: "is reported as automated",
		},
		{
			name:    "writing what the source holds is answered written",
			faulty:  func(s *writingScanner) { s.rewrites = true },
			check:   written,
			wantMsg: "is answered unchanged",
		},
		{
			name:    "a finding the source does not hold is answered written",
			faulty:  func(s *writingScanner) { s.findsEverything = true },
			check:   written,
			wantMsg: "one for a finding the source does not hold is not found",
		},
		{
			name:    "a reset leaves the status",
			faulty:  func(s *writingScanner) { s.keepsOnReset = true },
			check:   written,
			wantMsg: "the scan after a reset still reports the status",
		},
		{
			name:    "an artifact without digest is written for",
			faulty:  func(s *writingScanner) { s.anyArtifact = true },
			check:   func(t testingT, s scan.Scanner) { checkWriterNeedsDigest(t, s, writeback) },
			wantMsg: "without one the write must be refused as unsupported",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			conforming := &writingScanner{fakeScanner: fakeScanner{tempDir: t.TempDir()}}
			require.Empty(t, failuresOf(t, func(recorded testingT) { tt.check(recorded, conforming) }),
				"the check must pass for a conforming writer")

			faulty := &writingScanner{fakeScanner: fakeScanner{tempDir: t.TempDir()}}
			tt.faulty(faulty)
			require.Contains(t, failuresOf(t, func(recorded testingT) { tt.check(recorded, faulty) }), tt.wantMsg)
		})
	}

	t.Run("a scanner that declares write-back without a writer", func(t *testing.T) {
		require.Contains(t, failuresOf(t, func(recorded testingT) {
			checkCapabilities(recorded, declaring{&fakeScanner{tempDir: t.TempDir()}})
		}), "a scanner that declares write-back implements scan.AssessmentWriter")
	})
}

// declaring declares write-back for a scanner that has no writer.
type declaring struct{ scan.Scanner }

func (d declaring) Capabilities(ctx context.Context) (scan.Capabilities, error) {
	declared, err := d.Scanner.Capabilities(ctx)
	declared.Writeback = true
	return declared, err
}
