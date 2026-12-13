package privilege

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/casbin/casbin/v3"
	"github.com/casbin/casbin/v3/model"
)

// modelText is the FIXED casbin model for portable-plugin privilege checks. It
// is authored and versioned with the code and is never derived from user
// configuration -- only the policy (the grants) is synthesized. This keeps the
// solution decoupled from casbin: the model encodes our evaluation semantics,
// and a user never sees casbin syntax.
//
// It defines two request families (ADR 0036, "Two request families, one
// model"). casbin selects a family by suffix: the no-suffix definitions
// (r/p/m) are the withResource family and the "2"-suffixed definitions
// (r2/p2/m2) are the withoutResource family.
//
//   - withResource (r = sub, obj, act): carries a resource (obj). Used for the
//     authoritative call-time check of a scoped privilege against a specific
//     target. A policy obj of "*" matches any target; otherwise the request obj
//     must glob-match the policy obj.
//   - withoutResource (r2 = sub, act): carries no resource. Used for the startup
//     kind-existence gate ("does the plugin hold a grant of this kind at all?")
//     AND for call-time checks of privileges that have no resource (for example
//     a guest creating a temp file under fs:temp). It is therefore NOT a
//     startup-only family.
//
// The effect is allow-only: a request is permitted iff some matching policy
// line has eft == allow. There are no deny rules; a grant only ever adds an
// ability (ADR 0036, "Allow-only, additive").
//
// The trailing "# ..." comments on each "2"-suffixed line document what the
// "2" suffix signifies; casbin ignores them.
const modelText = `
[request_definition]
r = sub, obj, act
r2 = sub, act # "2" = the withoutResource family (no obj): startup gate + call-time checks of resourceless privileges

[policy_definition]
p = sub, obj, act, eft
p2 = sub, act, eft # "2" = withoutResource policy lines (every grant produces one; scoped grants also produce a p line)

[policy_effect]
e = some(where (p.eft == allow))

[matchers]
m = r.sub == p.sub && r.act == p.act && (p.obj == "*" || globMatch(r.obj, p.obj))
m2 = r2.sub == p2.sub && r2.act == p2.act # "2" = withoutResource matcher: compares sub+act only, ignoring any resource
`

// withResourceContext selects the withResource request family (r/p/e/m): the
// call-time check of a scoped privilege against a specific target.
var withResourceContext = casbin.NewEnforceContext("")

// withoutResourceContext selects the withoutResource request family
// (r2/p2/m2). It is used BOTH by the startup kind-existence gate AND by
// call-time checks of privileges that carry no resource (e.g. fs:temp when a
// guest creates a temp file) -- it is not startup-only. casbin's EnforceContext
// selects by suffix; "2" maps to r2/p2/m2. There is no e2 in the model, so the
// effect reuses the shared allow-only effect e (EType "e"), which is exactly
// what this family needs.
var withoutResourceContext = casbin.EnforceContext{RType: "r2", PType: "p2", EType: "e", MType: "m2"}

// Enforcer evaluates privilege checks for one plugin's grants. It is built by
// Compile from a set of Grants; the casbin policy inside is synthesized, never
// supplied by the user verbatim.
type Enforcer struct {
	e *casbin.Enforcer
}

// Compile synthesizes a casbin policy from the given grants for the named
// plugin and returns an Enforcer over it. Per ADR 0036:
//
//   - a withoutResource grant yields one withoutResource policy line (p2);
//   - a withResource grant yields BOTH a withoutResource line (p2, so the
//     startup kind-existence check passes without a target) AND a withResource
//     line (p, carrying Wildcard for a broad grant or the specific Target).
//
// An unknown privilege kind is an error: we refuse to compile a policy we do
// not understand rather than silently dropping a grant.
func Compile(ctx context.Context, pluginID string, grants []Grant) (*Enforcer, error) {
	m, err := model.NewModelFromString(modelText)
	if err != nil {
		return nil, fmt.Errorf("loading privilege model: %w", err)
	}
	e, err := casbin.NewEnforcer(m)
	if err != nil {
		return nil, fmt.Errorf("creating privilege enforcer: %w", err)
	}

	for _, g := range grants {
		if !Known(g.Kind) {
			return nil, fmt.Errorf("unknown privilege kind %q in grant for plugin %q", g.Kind, pluginID)
		}

		// Every grant, with or without a resource, establishes that the plugin
		// holds this kind -- the withoutResource (p2) line the startup gate and
		// resourceless call-time checks use.
		if _, err := e.AddNamedPolicy("p2", pluginID, string(g.Kind), "allow"); err != nil {
			return nil, fmt.Errorf("adding withoutResource policy for %q/%q: %w", pluginID, g.Kind, err)
		}

		if HasResource(g.Kind) {
			target := g.Target
			if target == "" {
				target = Wildcard
			}
			if _, err := e.AddNamedPolicy("p", pluginID, target, string(g.Kind), "allow"); err != nil {
				return nil, fmt.Errorf("adding withResource policy for %q/%q: %w", pluginID, g.Kind, err)
			}
		}
	}

	return &Enforcer{e: e}, nil
}

// CheckKindGranted is the withoutResource enforce primitive: it reports whether
// the plugin holds a grant of the given privilege KIND at all, ignoring any
// target. It carries no timing meaning -- it is used both by the startup gate
// (CheckStartupGate) and by the call-time authorization of a privilege that has
// no resource (CheckCall's resourceless branch). It uses the withoutResource
// request family.
func (en *Enforcer) CheckKindGranted(pluginID string, kind Kind) (bool, error) {
	ok, err := en.e.Enforce(withoutResourceContext, pluginID, string(kind))
	if err != nil {
		return false, fmt.Errorf("withoutResource privilege check for %q/%q: %w", pluginID, kind, err)
	}
	return ok, nil
}

// MissingRequired returns, in sorted order, the required privilege kinds the
// plugin was NOT granted. An empty result means every required kind is granted.
// It is the kind-existence over-approximation: it ignores targets (the
// withoutResource check -- target absence is intrinsic to the check, not a
// startup artifact) and is sound precisely because the policy is allow-only.
func (en *Enforcer) MissingRequired(pluginID string, required []Kind) ([]Kind, error) {
	var missing []Kind
	for _, k := range required {
		ok, err := en.CheckKindGranted(pluginID, k)
		if err != nil {
			return nil, err
		}
		if !ok {
			missing = append(missing, k)
		}
	}
	sort.Slice(missing, func(i, j int) bool { return missing[i] < missing[j] })
	return missing, nil
}

// CheckStartupGate is the coarse, fail-fast startup gate: it fails if the plugin
// is missing a grant for any required privilege kind, returning an error naming
// the missing kinds. It is purpose-named for the startup checkpoint and is built
// on the kind-grant primitive; it performs no target scoping (targets are not
// known at startup).
func (en *Enforcer) CheckStartupGate(pluginID string, required []Kind) error {
	missing, err := en.MissingRequired(pluginID, required)
	if err != nil {
		return err
	}
	if len(missing) > 0 {
		strs := make([]string, len(missing))
		for i, k := range missing {
			strs[i] = string(k)
		}
		return fmt.Errorf("plugin %q is missing required privilege(s): %s", pluginID, strings.Join(strs, ", "))
	}
	return nil
}

// CheckCall is the authoritative, per-call check: it reports whether the plugin
// may perform the given privilege KIND against the specific TARGET resource.
//
// For a privilege with a resource it uses the withResource family against the
// target. For a privilege without a resource (pass an empty target) its
// call-time authorization is, by design, identical to its kind grant: there is
// no target to scope, and the allow-only model means a granted resourceless
// kind is always authorized. This invariant -- a resourceless privilege's
// call-time authorization IS its kind grant -- is why this branch delegates to
// CheckKindGranted (the same query the startup gate uses), not a coincidence of
// the current privilege set.
func (en *Enforcer) CheckCall(pluginID string, kind Kind, target string) (bool, error) {
	if !HasResource(kind) {
		return en.CheckKindGranted(pluginID, kind)
	}
	ok, err := en.e.Enforce(withResourceContext, pluginID, target, string(kind))
	if err != nil {
		return false, fmt.Errorf("withResource privilege check for %q/%q target %q: %w", pluginID, kind, target, err)
	}
	return ok, nil
}
