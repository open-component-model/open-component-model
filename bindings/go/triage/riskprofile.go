package triage

import (
	"errors"
	"fmt"
	"strconv"

	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
)

const (
	// LabelRiskProfile is the label that carries the risk profile of a resource or, as
	// the fallback for all its resources, of a component.
	LabelRiskProfile = "security.ocm.software/risk-profile"
	// LabelRiskProfileLegacy is the former name of LabelRiskProfile. It is still read.
	LabelRiskProfileLegacy = "gardener.cloud/cve-categorisation"
)

// Values of the members of a RiskProfile.
const (
	NetworkExposurePrivate   = "private"
	NetworkExposureProtected = "protected"
	NetworkExposurePublic    = "public"

	UserInteractionOperator = "operator"
	UserInteractionEndUser  = "end-user"
	// userInteractionLegacyOperator is the former spelling of UserInteractionOperator.
	userInteractionLegacyOperator = "gardener-operator"

	RequirementNone = "none"
	RequirementLow  = "low"
	RequirementHigh = "high"
)

// RiskProfile describes how a resource is exposed and what it has to protect. A
// rescoring rule set weighs the CVSS metrics of a vulnerability against it.
//
// Every member is optional; an empty one says nothing and matches no rule.
type RiskProfile struct {
	// NetworkExposure is private, protected or public.
	NetworkExposure string `json:"network_exposure,omitempty"`
	// AuthenticationEnforced says whether the resource can only be reached authenticated.
	AuthenticationEnforced *bool `json:"authentication_enforced,omitempty"`
	// UserInteraction says who interacts with the resource: operator or end-user.
	UserInteraction string `json:"user_interaction,omitempty"`
	// ConfidentialityRequirement is none, low or high.
	ConfidentialityRequirement string `json:"confidentiality_requirement,omitempty"`
	// IntegrityRequirement is none, low or high.
	IntegrityRequirement string `json:"integrity_requirement,omitempty"`
	// AvailabilityRequirement is none, low or high.
	AvailabilityRequirement string `json:"availability_requirement,omitempty"`
	// Comment explains the profile.
	Comment string `json:"comment,omitempty"`
}

// profileAttribute indexes the members of a RiskProfile a rule can refer to.
type profileAttribute uint8

const (
	attributeNetworkExposure profileAttribute = iota
	attributeAuthenticationEnforced
	attributeUserInteraction
	attributeConfidentialityRequirement
	attributeIntegrityRequirement
	attributeAvailabilityRequirement
	attributeCount
)

// profileAttributes describes the members a rule can refer to: their name and, except
// for the boolean one, their values.
var profileAttributes = [attributeCount]struct {
	name   string
	values []string
}{
	attributeNetworkExposure:            {"network_exposure", []string{NetworkExposurePrivate, NetworkExposureProtected, NetworkExposurePublic}},
	attributeAuthenticationEnforced:     {"authentication_enforced", nil},
	attributeUserInteraction:            {"user_interaction", []string{UserInteractionOperator, UserInteractionEndUser}},
	attributeConfidentialityRequirement: {"confidentiality_requirement", []string{RequirementNone, RequirementLow, RequirementHigh}},
	attributeIntegrityRequirement:       {"integrity_requirement", []string{RequirementNone, RequirementLow, RequirementHigh}},
	attributeAvailabilityRequirement:    {"availability_requirement", []string{RequirementNone, RequirementLow, RequirementHigh}},
}

// attributeOf returns the value of a member in the spelling rules use: the literal, "true"
// or "false" for the boolean, "" when it is not set.
func attributeOf(p *RiskProfile, a profileAttribute) string {
	switch a {
	case attributeNetworkExposure:
		return p.NetworkExposure
	case attributeAuthenticationEnforced:
		if p.AuthenticationEnforced == nil {
			return ""
		}
		return strconv.FormatBool(*p.AuthenticationEnforced)
	case attributeUserInteraction:
		return p.UserInteraction
	case attributeConfidentialityRequirement:
		return p.ConfidentialityRequirement
	case attributeIntegrityRequirement:
		return p.IntegrityRequirement
	default:
		return p.AvailabilityRequirement
	}
}

// Validate checks that every member that is set has one of its values.
func (p RiskProfile) Validate() error {
	var errs []error
	for a := range attributeCount {
		if a == attributeAuthenticationEnforced {
			continue
		}
		if value := attributeOf(&p, a); value != "" {
			if _, err := normaliseProfileValue(a, value); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

// normaliseProfileValue returns a value of a profile member in its current spelling.
func normaliseProfileValue(a profileAttribute, value string) (string, error) {
	if a == attributeUserInteraction && value == userInteractionLegacyOperator {
		return UserInteractionOperator, nil
	}
	for _, known := range profileAttributes[a].values {
		if known == value {
			return known, nil
		}
	}
	return "", fmt.Errorf("invalid %s %q, must be one of %q", profileAttributes[a].name, value, profileAttributes[a].values)
}

// RiskProfileFromLabels returns the risk profile of a resource: the one its own labels
// carry, else the one of its component. It reports false when neither has one.
//
// The profile is the value of the label LabelRiskProfile or of its former name
// LabelRiskProfileLegacy. A label that is there and cannot be read is an error; it is
// not passed over in favour of the component's.
func RiskProfileFromLabels(resourceLabels, componentLabels []descriptor.Label) (RiskProfile, bool, error) {
	for _, labels := range [][]descriptor.Label{resourceLabels, componentLabels} {
		for _, name := range []string{LabelRiskProfile, LabelRiskProfileLegacy} {
			for i := range labels {
				if labels[i].Name != name {
					continue
				}
				profile, err := riskProfileFromLabel(&labels[i])
				if err != nil {
					return RiskProfile{}, false, err
				}
				return profile, true, nil
			}
		}
	}
	return RiskProfile{}, false, nil
}

func riskProfileFromLabel(label *descriptor.Label) (RiskProfile, error) {
	var profile RiskProfile
	if err := label.GetValue(&profile); err != nil {
		return RiskProfile{}, fmt.Errorf("invalid value of label %s: %w", label.Name, err)
	}
	if profile.UserInteraction == userInteractionLegacyOperator {
		profile.UserInteraction = UserInteractionOperator
	}
	if err := profile.Validate(); err != nil {
		return RiskProfile{}, fmt.Errorf("invalid value of label %s: %w", label.Name, err)
	}
	return profile, nil
}
