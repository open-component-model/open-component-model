package triage

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"

	"ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/scan"
)

// Policy is a triage policy: everything that decides how findings are categorised,
// which rescorings and external assessments count, when findings are due, and which
// decisions are written back to the source of a finding. Two policies with the same
// Hash decide the same.
//
// A Policy is made by NewPolicy or read by ParsePolicy and is not meant to be changed
// afterwards; it can be used from several goroutines. Its JSON form,
// {"findings": [...], "external_assessments": [...]} with the member "writeback": [...]
// when the policy writes decisions back, is what JSON returns, what ParsePolicy reads
// and what Hash is computed from.
type Policy struct {
	// Hash identifies the policy: the SHA-256 of its JSON form. See Hash.
	Hash string `json:"-"`
	// Findings are the finding configurations, one per finding type.
	Findings []FindingConfig `json:"findings"`
	// External says how the assessments of external sources are read, one entry per
	// source. A source without entry is not read at all.
	External []ExternalSource `json:"external_assessments"`
	// Writeback says which decisions are written back to which source, one entry per
	// source. Nothing is written to a source without entry, and a policy without any
	// has no such member in its JSON form: it is the policy it was before there was
	// write-back, with the hash it had.
	Writeback []WritebackSource `json:"writeback,omitempty"`

	// document is the JSON form the policy was made of or read from, in canonical
	// spelling. Hash is its SHA-256.
	document []byte
}

// policyDocument is the JSON form of a triage policy.
type policyDocument struct {
	Findings  []FindingConfig   `json:"findings"`
	External  []ExternalSource  `json:"external_assessments"`
	Writeback []WritebackSource `json:"writeback,omitempty"`
}

// toPolicy returns the policy a decoded document is, with its canonical spelling.
func (doc policyDocument) toPolicy(document []byte) Policy {
	return Policy{
		Hash: sha256Hex(document), Findings: doc.Findings, External: doc.External, Writeback: doc.Writeback, document: document,
	}
}

// canonicalJSON returns a JSON document in the one spelling a hash is computed from:
// the members of every object in alphabetical order, numbers in their shortest form, no
// insignificant whitespace. It depends on the document alone, not on the types of this
// package, so that what was stored once hashes the same with every version of it.
func canonicalJSON(data []byte) ([]byte, error) {
	var document any
	if err := json.Unmarshal(data, &document); err != nil {
		return nil, err
	}
	return json.Marshal(document, runtime.JSONOptions)
}

func sha256Hex(document []byte) string {
	sum := sha256.Sum256(document)
	return hex.EncodeToString(sum[:])
}

// NewPolicy makes a policy of finding configurations and external sources: the policy a
// configuration proposes.
//
// It validates both, spells out every default, orders the finding configurations by type
// and the external sources by source, and adds the built-in external sources
// (DefaultExternalSources) that external has no entry for. What it adds depends on the
// version of this package: the same arguments may give a policy with another hash once
// the built-in sources or the defaults change. That is intended, a changed default is a
// new policy that has to be put in force like any other. A policy that was stored is
// read with ParsePolicy, which adds nothing.
//
// Options add what a policy has only when it is asked for: WithWriteback the sources
// decisions are written back to, ordered by source. Without it the policy writes nothing
// back and is, hash included, what it is without the option.
//
// The policy shares nothing with the arguments.
func NewPolicy(cfgs []FindingConfig, external []ExternalSource, opts ...PolicyOption) (Policy, error) {
	proposed := policyDocument{
		Findings: slices.Clone(cfgs),
		External: withBuiltInSources(external),
	}
	for _, opt := range opts {
		opt(&proposed)
	}
	proposed.Writeback = normaliseWriteback(proposed.Writeback)
	if proposed.Findings == nil {
		proposed.Findings = []FindingConfig{}
	}
	slices.SortStableFunc(proposed.Findings, func(a, b FindingConfig) int {
		return strings.Compare(string(a.Type), string(b.Type))
	})

	// Written and read once, the configurations are copies of their own and carry
	// their defaults; written again, the document says everything the policy is.
	data, err := json.Marshal(proposed, runtime.JSONOptions)
	if err != nil {
		return Policy{}, fmt.Errorf("failed to encode triage policy: %w", err)
	}
	doc, err := decodePolicy(data)
	if err != nil {
		return Policy{}, err
	}
	data, err = json.Marshal(doc, runtime.JSONOptions)
	if err != nil {
		return Policy{}, fmt.Errorf("failed to encode triage policy: %w", err)
	}
	document, err := canonicalJSON(data)
	if err != nil {
		return Policy{}, fmt.Errorf("failed to encode triage policy: %w", err)
	}
	return doc.toPolicy(document), nil
}

// ParsePolicy reads a policy from its JSON form, as Policy.JSON returns it.
//
// The policy is exactly what data says: nothing is added, neither a built-in external
// source nor anything else a later version of this package may come with. Its Hash is
// computed from data alone, whatever the order of the members of its objects and
// however its numbers are spelled, and therefore equals the hash the policy had when
// it was written, with any version of this package.
//
// A caller that keeps policies under their hash compares Policy.Hash with the key it
// read the policy under and treats a mismatch as corruption of what it stored.
func ParsePolicy(data []byte) (Policy, error) {
	doc, err := decodePolicy(data)
	if err != nil {
		return Policy{}, err
	}
	document, err := canonicalJSON(data)
	if err != nil {
		return Policy{}, fmt.Errorf("failed to decode triage policy: %w", err)
	}
	return doc.toPolicy(document), nil
}

// decodePolicy reads and validates the JSON form of a policy.
//
// A stored policy has every member NewPolicy knew when it was written. A member that is
// added to the configuration types later is missing in it, so its absence has to mean
// what the policy did before the member existed.
func decodePolicy(data []byte) (policyDocument, error) {
	var doc policyDocument
	if err := json.Unmarshal(data, &doc); err != nil {
		return policyDocument{}, fmt.Errorf("failed to decode triage policy: %w", err)
	}
	var errs []error
	if err := validateConfigs(doc.Findings); err != nil {
		errs = append(errs, err)
	}
	sources := make(map[string]struct{}, len(doc.External))
	for i := range doc.External {
		source := &doc.External[i]
		if err := source.Validate(); err != nil {
			errs = append(errs, err)
			continue
		}
		if _, ok := sources[source.Source]; ok {
			errs = append(errs, fmt.Errorf("more than one external source %q", source.Source))
		}
		sources[source.Source] = struct{}{}
	}
	if err := validateWriteback(doc.Writeback, doc.Findings); err != nil {
		errs = append(errs, err)
	}
	if err := errors.Join(errs...); err != nil {
		return policyDocument{}, fmt.Errorf("invalid triage policy: %w", err)
	}
	return doc, nil
}

// Hash returns the identifier of the triage policy a configuration proposes: the Hash of
// NewPolicy(cfgs, external, opts...).
//
// The hash of a policy is the SHA-256, in lower case hex, of its JSON form (Policy.JSON):
// the document {"findings": [...], "external_assessments": [...]}, with the member
// "writeback": [...] when the policy writes decisions back and without it otherwise,
// with the members of every object in alphabetical order, numbers in their shortest form
// and no insignificant whitespace. For a policy made by NewPolicy the document has the
// finding configurations ordered by type, the external sources (with the built-in ones
// for every source that is not given) ordered by source, their accepted meanings in a
// fixed order, the write-back sources ordered by source, and every default spelled out.
//
// Everything a configuration says is part of it, including members this package does not
// interpret. How it was spelled is not: "30", "30d" and "2592000s" are the same allowed
// processing time, a single rescoring mode is the same as a list of one, and the order
// in which finding types, external sources or the members of an object were written
// does not matter.
func Hash(cfgs []FindingConfig, external []ExternalSource, opts ...PolicyOption) (string, error) {
	policy, err := NewPolicy(cfgs, external, opts...)
	return policy.Hash, err
}

// JSON returns the JSON form of the policy: the document it was made of or read from,
// in canonical spelling. Its SHA-256 is the Hash of the policy, and ParsePolicy gives
// the same policy with the same hash back.
func (p Policy) JSON() ([]byte, error) {
	if p.document != nil {
		return slices.Clone(p.document), nil
	}
	// A policy that was put together in code.
	data, err := json.Marshal(policyDocument{Findings: p.Findings, External: p.External, Writeback: p.Writeback}, runtime.JSONOptions)
	if err != nil {
		return nil, fmt.Errorf("failed to encode triage policy: %w", err)
	}
	return canonicalJSON(data)
}

// Config returns the configuration of a finding type.
func (p Policy) Config(t scan.FindingType) (*FindingConfig, bool) {
	for i := range p.Findings {
		if p.Findings[i].Type == t {
			return &p.Findings[i], true
		}
	}
	return nil, false
}
