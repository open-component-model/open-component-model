package triage

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"ocm.software/open-component-model/bindings/go/scan"
)

// Members of the data of a finding this package reads.
const (
	memberSeverity       = "severity"
	memberCVSSScore      = "cvss_score"
	memberCVSS           = "cvss"
	memberPackageName    = "package_name"
	memberPackageVersion = "package_version"
	memberCVE            = "cve"
	memberAliases        = "aliases"
	memberPURL           = "purl"
	memberLicense        = "license"
	memberName           = "name"
	memberLabels         = "labels"
	memberFinding        = "finding"
	memberGroupHash      = "group_hash"
	memberKey            = "key"
)

// absent is what a missing or null member contributes to a key. odg-core writes it this
// way; a key made of several members is therefore never empty.
const absent = "None"

// Subject is what a rescoring matches a finding on. It survives a change of the scanner:
// a package is known by its package URL as well as by its name, an issue by every id it
// goes by.
type Subject struct {
	// Keys are the alternative keys of the package the finding is about. A finding may
	// have several; a rescoring carries exactly one. Finding types that are not about a
	// package have the one key "".
	Keys []string
	// IDs are the alternative ids of the issue.
	IDs []string
}

// Matches reports whether a rescoring with the subject r is about the finding with the
// subject f: the key of r is one of the keys of f, and they share an id.
func (r Subject) Matches(f Subject) bool {
	if len(r.Keys) == 0 || !slices.Contains(f.Keys, r.Keys[0]) {
		return false
	}
	for _, id := range r.IDs {
		if slices.Contains(f.IDs, id) {
			return true
		}
	}
	return false
}

// ObservationKey returns what identifies a finding of type t among the findings one
// source reports for one artifact, given the data of the finding:
//
//	finding/vulnerability   package_name, package_version, cve (scan.VulnerabilityFinding.Key)
//	finding/license         package_name, package_version, license.name
//	finding/ip              package_name, package_version, license.name, labels, policy_violation.name
//	finding/malware         finding.content_digest, finding.filename, finding.malware
//	finding/osid            osid.ID
//	finding/sast            sast_status, sub_type
//	finding/codeql          codeql_status, repo_url, language
//	finding/ghas            html_url
//	finding/diki            provider_id, ruleset_id, rule_id
//	finding/crypto          standard, asset.asset_type, the identifying properties of the asset
//	finding/inventory       provider_name, resource_kind, resource_name
//	finding/falco, kyverno  finding.group_hash
//	any other type          key
//
// Members are joined with "|"; labels are sorted and joined with ",". These are the keys
// of odg-core, including "None" for a member that is missing; the key of a vulnerability
// is the one its scan.VulnerabilityFinding has. The key is "" when a finding of another
// type has no "key", or one of the falco and kyverno types no group hash.
func ObservationKey(t scan.FindingType, data map[string]any) (string, error) {
	switch t {
	case scan.FindingTypeVulnerability:
		identity, err := vulnerabilityIdentity(data)
		if err != nil {
			return "", err
		}
		return identity.Key(), nil
	case FindingTypeLicense:
		return joinKeyParts(data[memberPackageName], data[memberPackageVersion], lookupMember(data, memberLicense, memberName))
	case FindingTypeIP:
		labels, err := labelsKey(data)
		if err != nil {
			return "", err
		}
		return joinKeyParts(data[memberPackageName], data[memberPackageVersion], lookupMember(data, memberLicense, memberName),
			labels, lookupMember(data, "policy_violation", memberName))
	case FindingTypeMalware:
		return malwareKey(data[memberFinding])
	case FindingTypeOSID:
		return joinKeyParts(lookupMember(data, "osid", "ID"))
	case FindingTypeSAST:
		return joinKeyParts(data["sast_status"], data["sub_type"])
	case FindingTypeCodeQL:
		return joinKeyParts(data["codeql_status"], data["repo_url"], data["language"])
	case FindingTypeGHAS:
		return joinKeyParts(data["html_url"])
	case FindingTypeDiki:
		return joinKeyParts(data["provider_id"], data["ruleset_id"], data["rule_id"])
	case FindingTypeCrypto:
		asset, err := cryptoAssetKey(data["asset"])
		if err != nil {
			return "", err
		}
		return joinKeyParts(data["standard"], asset)
	case FindingTypeInventory:
		return joinKeyParts(data["provider_name"], data["resource_kind"], data["resource_name"])
	case FindingTypeFalco, FindingTypeKyverno:
		return singleMemberKey(lookupMember(data, memberFinding, memberGroupHash))
	default:
		return singleMemberKey(data[memberKey])
	}
}

// FindingSubject returns the subject of a finding of type t, given its data:
//
//	finding/vulnerability  Keys: the package URL without version, qualifiers and subpath
//	                       (when the finding has one), package_name; IDs: cve, aliases
//	finding/license        Keys: package_name; IDs: license.name
//	finding/ip             Keys: package_name; IDs: the sorted labels joined with ","
//	any other type         Keys: ""; IDs: ObservationKey
func FindingSubject(t scan.FindingType, data map[string]any) (Subject, error) {
	switch t {
	case scan.FindingTypeVulnerability:
		identity, err := vulnerabilityIdentity(data)
		if err != nil {
			return Subject{}, err
		}
		subject := Subject{
			Keys: make([]string, 0, 2),
			IDs:  append(make([]string, 0, 1+len(identity.Aliases)), identity.CVE),
		}
		if purl := purlWithoutVersion(identity.PURL); purl != "" && purl != identity.PackageName {
			subject.Keys = append(subject.Keys, purl)
		}
		subject.Keys = append(subject.Keys, identity.PackageName)
		for _, alias := range identity.Aliases {
			if alias != "" && !slices.Contains(subject.IDs, alias) {
				subject.IDs = append(subject.IDs, alias)
			}
		}
		return subject, nil
	case FindingTypeLicense:
		license := licenseName(data)
		if license == "" {
			return Subject{}, errors.New("licence finding without license.name")
		}
		return packageSubject(data, license), nil
	case FindingTypeIP:
		labels, err := labelsKey(data)
		if err != nil {
			return Subject{}, err
		}
		return packageSubject(data, labels), nil
	default:
		key, err := ObservationKey(t, data)
		if err != nil {
			return Subject{}, err
		}
		return Subject{Keys: []string{""}, IDs: []string{key}}, nil
	}
}

// LineageSubject returns what identifies the issue of a finding across the versions of
// a resource and of the package it is in. Discovery dates are kept by it. It is the key
// odg-core grouped findings and their rescorings by:
//
//	finding/vulnerability  package_name, cve
//	finding/license        package_name, license.name
//	finding/ip             package_name, the sorted labels joined with ","
//	any other type         ObservationKey
func LineageSubject(t scan.FindingType, data map[string]any) (string, error) {
	switch t {
	case scan.FindingTypeVulnerability:
		identity, err := vulnerabilityIdentity(data)
		if err != nil {
			return "", err
		}
		return identity.PackageName + "|" + identity.CVE, nil
	case FindingTypeLicense:
		return joinKeyParts(data[memberPackageName], lookupMember(data, memberLicense, memberName))
	case FindingTypeIP:
		labels, err := labelsKey(data)
		if err != nil {
			return "", err
		}
		return joinKeyParts(data[memberPackageName], labels)
	default:
		return ObservationKey(t, data)
	}
}

// RescoringSubject returns the subject of a rescoring of findings of type t, given the
// selector the rescoring was made with: the reduced form of a finding that says which
// findings it is about.
//
//	finding/vulnerability  {package_name, cve} and optionally purl and aliases. Keys: the
//	                       package URL without version when given, else package_name;
//	                       IDs: cve, aliases
//	finding/license        {package_name, license: {name}}
//	finding/ip             {package_name, labels}
//	finding/malware        {content_digest, filename, malware}
//	finding/falco, kyverno {group_hash}
//	any other type         the members ObservationKey reads
//
// The data of a finding is a selector for that finding: a rescoring made from it matches
// the finding, and every finding FindingSubject gives a subject it Matches.
func RescoringSubject(t scan.FindingType, selector map[string]any) (Subject, error) {
	switch t {
	case scan.FindingTypeVulnerability, FindingTypeLicense, FindingTypeIP:
		subject, err := FindingSubject(t, selector)
		if err != nil {
			return Subject{}, err
		}
		// A rescoring is about one package key: the most precise one it was given.
		subject.Keys = subject.Keys[:1]
		return subject, nil
	case FindingTypeMalware:
		if _, nested := selector[memberFinding]; !nested {
			key, err := malwareKey(selector)
			if err != nil {
				return Subject{}, err
			}
			return Subject{Keys: []string{""}, IDs: []string{key}}, nil
		}
	case FindingTypeFalco, FindingTypeKyverno:
		if _, nested := selector[memberFinding]; !nested {
			key, err := singleMemberKey(selector[memberGroupHash])
			if err != nil {
				return Subject{}, err
			}
			return Subject{Keys: []string{""}, IDs: []string{key}}, nil
		}
	}
	return FindingSubject(t, selector)
}

// legacyKey returns the key odg-core grouped a rescoring with the given subject by. It
// equals the LineageSubject of the findings the rescoring was about there.
func (r Subject) legacyKey() string {
	if len(r.Keys) == 0 || len(r.IDs) == 0 {
		return ""
	}
	if r.Keys[0] == "" {
		return r.IDs[0]
	}
	return r.Keys[0] + "|" + r.IDs[0]
}

// vulnerabilityIdentity reads what identifies a vulnerability from its data. The key of
// the result is the key of the finding.
func vulnerabilityIdentity(data map[string]any) (scan.VulnerabilityFinding, error) {
	var identity scan.VulnerabilityFinding
	var ok bool
	if identity.PackageName, ok = data[memberPackageName].(string); !ok || identity.PackageName == "" {
		return identity, errors.New("vulnerability without package_name")
	}
	if identity.CVE, ok = data[memberCVE].(string); !ok || identity.CVE == "" {
		return identity, errors.New("vulnerability without cve")
	}
	identity.PackageVersion, _ = data[memberPackageVersion].(string)
	identity.PURL, _ = data[memberPURL].(string)
	aliases, err := toStringList(data[memberAliases])
	if err != nil {
		return identity, fmt.Errorf("aliases: %w", err)
	}
	identity.Aliases = aliases
	return identity, nil
}

// packageSubject returns the subject of a finding about a package with a single id.
func packageSubject(data map[string]any, id string) Subject {
	name, _ := data[memberPackageName].(string)
	return Subject{Keys: []string{name}, IDs: []string{id}}
}

// purlWithoutVersion returns a package URL without its version, qualifiers and subpath.
func purlWithoutVersion(purl string) string {
	if i := strings.IndexByte(purl, '#'); i >= 0 {
		purl = purl[:i]
	}
	if i := strings.IndexByte(purl, '?'); i >= 0 {
		purl = purl[:i]
	}
	// An "@" in a namespace or a name is percent-encoded; one that is written out
	// behind the last "/" starts the version.
	if i := strings.LastIndexByte(purl, '@'); i > strings.LastIndexByte(purl, '/') {
		purl = purl[:i]
	}
	return purl
}

// licenseName returns the name of the licence a licence finding is about.
func licenseName(data map[string]any) string {
	name, _ := lookupMember(data, memberLicense, memberName).(string)
	return name
}

// malwareKey returns the key of the details of a malware finding.
func malwareKey(details any) (string, error) {
	finding, _ := details.(map[string]any)
	return joinKeyParts(finding["content_digest"], finding["filename"], finding["malware"])
}

// cryptoAssetKey returns the key of the asset of a crypto finding: its type and the
// properties that identify an asset of that type.
func cryptoAssetKey(value any) (string, error) {
	asset, _ := value.(map[string]any)
	properties, _ := asset["properties"].(map[string]any)
	var parts []any
	switch assetType, _ := asset["asset_type"].(string); assetType {
	case "algorithm":
		parts = []any{properties[memberName], properties["primitive"], properties["parameter_set_identifier"], properties["curve"], properties["padding"]}
	case "certificate":
		parts = []any{properties["kind"], properties["validity_years"], properties["signature_algorithm_ref"], properties["subject_public_key_ref"]}
	case "library":
		parts = []any{properties[memberName], properties["version"]}
		settings, err := toStringList(properties["crypto_settings"])
		if err != nil {
			return "", fmt.Errorf("crypto_settings: %w", err)
		}
		settings = slices.Sorted(slices.Values(settings))
		for _, setting := range settings {
			parts = append(parts, setting)
		}
	case "protocol":
		parts = []any{properties["type"], properties["version"]}
	case "related-crypto-material":
		parts = []any{properties["type"], properties["algorithm_ref"], properties["curve"], properties["size"]}
	default:
		parts = []any{properties[memberKey]}
	}
	key, err := joinKeyParts(parts...)
	if err != nil {
		return "", err
	}
	return joinKeyParts(asset["asset_type"], key)
}

// labelsKey returns the labels of a finding, sorted and joined with ",".
func labelsKey(data map[string]any) (string, error) {
	labels, err := toStringList(data[memberLabels])
	if err != nil {
		return "", fmt.Errorf("labels: %w", err)
	}
	return strings.Join(slices.Sorted(slices.Values(labels)), ","), nil
}

// lookupMember returns the member at the given path of nested objects, nil when there is none.
func lookupMember(data map[string]any, path ...string) any {
	var value any = data
	for _, name := range path {
		object, ok := value.(map[string]any)
		if !ok {
			return nil
		}
		value = object[name]
	}
	return value
}

// toStringList reads a list of strings, which is a []string when it was built in this
// process and a []any when it was decoded from JSON.
func toStringList(value any) ([]string, error) {
	switch list := value.(type) {
	case nil:
		return nil, nil
	case []string:
		return list, nil
	case []any:
		out := make([]string, 0, len(list))
		for _, item := range list {
			s, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("expected a string, got %T", item)
			}
			out = append(out, s)
		}
		return out, nil
	default:
		return nil, fmt.Errorf("expected a list of strings, got %T", value)
	}
}

// toNumber reads a JSON number.
func toNumber(value any) (float64, bool) {
	switch n := value.(type) {
	case float64:
		return n, true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	default:
		return 0, false
	}
}

// joinKeyParts joins the parts of a key with "|". A part that is missing is written as "None".
func joinKeyParts(parts ...any) (string, error) {
	var b strings.Builder
	for i, part := range parts {
		if i > 0 {
			b.WriteByte('|')
		}
		s, err := formatKeyPart(part)
		if err != nil {
			return "", err
		}
		b.WriteString(s)
	}
	return b.String(), nil
}

// singleMemberKey returns a key that is a single member, "" when it is missing.
func singleMemberKey(part any) (string, error) {
	if part == nil {
		return "", nil
	}
	return formatKeyPart(part)
}

func formatKeyPart(part any) (string, error) {
	switch value := part.(type) {
	case nil:
		return absent, nil
	case string:
		return value, nil
	case bool:
		return strconv.FormatBool(value), nil
	default:
		if n, ok := toNumber(part); ok {
			return strconv.FormatFloat(n, 'f', -1, 64), nil
		}
		return "", fmt.Errorf("a key cannot be made of a %T", part)
	}
}
