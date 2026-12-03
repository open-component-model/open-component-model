package triage

import (
	"fmt"
	"strings"
)

// Justification says why what a finding is about does not affect the artifact it was
// found in. The values are the status justifications of VEX (Vulnerability
// Exploitability eXchange), which CSAF, OpenVEX and others share: a rescoring that
// carries one can be exchanged as a VEX statement without losing its reason.
//
// The empty value is no justification.
type Justification string

const (
	// JustificationComponentNotPresent: the component the finding names is not part
	// of the artifact.
	JustificationComponentNotPresent Justification = "component_not_present"
	// JustificationVulnerableCodeNotPresent: the component is part of the artifact,
	// the vulnerable code is not, for example because it was left out of the build.
	JustificationVulnerableCodeNotPresent Justification = "vulnerable_code_not_present"
	// JustificationVulnerableCodeNotInExecutePath: the vulnerable code is there and is
	// never run.
	JustificationVulnerableCodeNotInExecutePath Justification = "vulnerable_code_not_in_execute_path"
	// JustificationVulnerableCodeCannotBeControlledByAdversary: the vulnerable code
	// runs, and an attacker has no way to make it do what the vulnerability needs.
	JustificationVulnerableCodeCannotBeControlledByAdversary Justification = "vulnerable_code_cannot_be_controlled_by_adversary"
	// JustificationInlineMitigationsAlreadyExist: protections that are built in keep
	// the vulnerability from being exploited.
	JustificationInlineMitigationsAlreadyExist Justification = "inline_mitigations_already_exist"
)

// justifications are the defined justifications, in the order VEX lists them.
var justifications = [...]Justification{
	JustificationComponentNotPresent,
	JustificationVulnerableCodeNotPresent,
	JustificationVulnerableCodeNotInExecutePath,
	JustificationVulnerableCodeCannotBeControlledByAdversary,
	JustificationInlineMitigationsAlreadyExist,
}

// Justifications returns the defined justifications. The caller owns the slice.
func Justifications() []Justification {
	return justifications[:]
}

// Validate checks that j is no justification or one of the defined ones.
func (j Justification) Validate() error {
	if j == "" {
		return nil
	}
	for _, defined := range justifications {
		if j == defined {
			return nil
		}
	}
	names := make([]string, len(justifications))
	for i, defined := range justifications {
		names[i] = string(defined)
	}
	return fmt.Errorf("unknown justification %q, must be one of %s", string(j), strings.Join(names, ", "))
}
