package privilege

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/casbin/casbin/v3"
	"github.com/casbin/casbin/v3/model"

	"ocm.software/open-component-model/bindings/go/runtime"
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
r3 = sub, obj, act # "3" = the subset-match family: obj is an identity matched by subset (OutboundConnection)

[policy_definition]
p = sub, obj, act, eft
p2 = sub, act, eft # "2" = withoutResource policy lines (every grant produces one; scoped grants also produce a with-resource line)
p3 = sub, obj, act, eft # "3" = subset-match policy lines (OutboundConnection grants; plus the shared p2 kind line)

[policy_effect]
e = some(where (p.eft == allow))

[matchers]
m = r.sub == p.sub && r.act == p.act && (p.obj == "*" || identityMatch(r.obj, p.obj)) # default-chain identity match (path glob + URL + equality)
m2 = r2.sub == p2.sub && r2.act == p2.act # "2" = withoutResource matcher: compares sub+act only, ignoring any resource
m3 = r3.sub == p3.sub && r3.act == p3.act && (p3.obj == "*" || identitySubsetMatch(r3.obj, p3.obj)) # "3" = subset matcher: grant identity subset of request
`

// withResourceContext selects the default-chain identity-match family (r/p/e/m):
// the call-time check of a with-resource privilege whose target is an IDENTITY
// matched by the default runtime.Identity.Match chain (path glob + URL
// defaulting + equality). Used by ocm:use-credential, ocm:see-content, and the
// repository read/write privileges.
var withResourceContext = casbin.NewEnforceContext("")

// withoutResourceContext selects the withoutResource request family
// (r2/p2/m2). It is used BOTH by the startup kind-existence gate AND by
// call-time checks of privileges that carry no resource (e.g. fs:temp when a
// guest creates a temp file) -- it is not startup-only. casbin's EnforceContext
// selects by suffix; "2" maps to r2/p2/m2. There is no e2 in the model, so the
// effect reuses the shared allow-only effect e (EType "e"), which is exactly
// what this family needs.
var withoutResourceContext = casbin.EnforceContext{RType: "r2", PType: "p2", EType: "e", MType: "m2"}

// subsetMatchContext selects the subset-match request family (r3/p3/m3): the
// call-time check of a with-resource privilege whose target is an IDENTITY
// matched by SUBSET (the grant identity must be a subset of the request
// identity). Currently only OutboundConnection uses it. Its matcher calls the
// registered identitySubsetMatch function. The effect reuses the shared
// allow-only effect e, as m2 does.
var subsetMatchContext = casbin.EnforceContext{RType: "r3", PType: "p3", EType: "e", MType: "m3"}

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

	// Two custom matchers back the with-resource families. Both receive the
	// request identity string and the grant identity string (both in
	// runtime.Identity's key=value,... form) and return a bool. Both sides are
	// well-formed by construction -- the request is the host's own resolved
	// identity, the grant comes from OCM config (un)marshalling -- so a parse
	// failure is an internal invariant breach, surfaced as an error
	// (fail-closed). Each matcher short-circuits the "*" wildcard in the model
	// BEFORE it runs, so neither parses "*".
	//
	//   - identityMatch (m family): the default runtime.Identity.Match chain
	//     (path glob + URL defaulting + equality). Used by ocm:use-credential,
	//     ocm:see-content, and the repository read/write privileges.
	//   - identitySubsetMatch (m3 family): request.Match(grant, IdentitySubset).
	//     The grant identity must be a SUBSET of the request identity, so a
	//     type-only grant permits anything of that type. Used by
	//     OutboundConnection.
	parseBoth := func(name string, args ...any) (req, grant runtime.Identity, err error) {
		reqStr, ok := args[0].(string)
		if !ok {
			return nil, nil, fmt.Errorf("%s: request target is not a string: %T", name, args[0])
		}
		grantStr, ok := args[1].(string)
		if !ok {
			return nil, nil, fmt.Errorf("%s: grant target is not a string: %T", name, args[1])
		}
		if req, err = runtime.ParseIdentity(reqStr); err != nil {
			return nil, nil, fmt.Errorf("%s: unparseable request identity %q (internal invariant): %w", name, reqStr, err)
		}
		if grant, err = runtime.ParseIdentity(grantStr); err != nil {
			return nil, nil, fmt.Errorf("%s: unparseable grant identity %q (internal invariant): %w", name, grantStr, err)
		}
		return req, grant, nil
	}
	e.AddFunction("identityMatch", func(args ...any) (any, error) {
		req, grant, err := parseBoth("identityMatch", args...)
		if err != nil {
			return false, err
		}
		return req.Match(grant), nil
	})
	e.AddFunction("identitySubsetMatch", func(args ...any) (any, error) {
		req, grant, err := parseBoth("identitySubsetMatch", args...)
		if err != nil {
			return false, err
		}
		// Grant must be a SUBSET of the request: every attribute the grant names
		// must be present-and-equal in the connection identity. A type-only grant
		// (just the type attribute) is a subset of any connection of that type,
		// so it permits anything; adding attributes narrows it. Match invokes the
		// chain matcher as matcher(receiver, arg), so with grant as the receiver
		// IdentitySubset is called as IdentitySubset(grant, request).
		return grant.Match(req, runtime.IdentityMatchingChainFn(runtime.IdentitySubset)), nil
	})

	for _, g := range grants {
		if !Known(g.Type) {
			return nil, fmt.Errorf("unknown privilege kind %q in grant for plugin %q", g.Type, pluginID)
		}

		// Every grant, with or without a resource, establishes that the plugin
		// holds this kind -- the withoutResource (p2) line the startup gate and
		// resourceless call-time checks use.
		if _, err := e.AddNamedPolicy("p2", pluginID, string(g.Type), "allow"); err != nil {
			return nil, fmt.Errorf("adding withoutResource policy for %q/%q: %w", pluginID, g.Type, err)
		}

		if HasResource(g.Type) {
			target := g.Target
			if target == "" {
				target = Wildcard
			}
			// Subset-matched kinds (OutboundConnection) go to the p3 family so
			// their target is matched by IdentitySubset; every other with-resource
			// kind goes to p (the default Identity.Match chain).
			policyType := "p"
			if UsesSubsetMatch(g.Type) {
				policyType = "p3"
			}
			if _, err := e.AddNamedPolicy(policyType, pluginID, target, string(g.Type), "allow"); err != nil {
				return nil, fmt.Errorf("adding withResource policy for %q/%q: %w", pluginID, g.Type, err)
			}
		}
	}

	return &Enforcer{e: e}, nil
}

// CheckTypeGranted is the withoutResource enforce primitive: it reports whether
// the plugin holds a grant of the given privilege KIND at all, ignoring any
// target. It carries no timing meaning -- it is used both by the startup gate
// (CheckStartupGate) and by the call-time authorization of a privilege that has
// no resource (CheckCall's resourceless branch). It uses the withoutResource
// request family.
func (en *Enforcer) CheckTypeGranted(pluginID string, typ Type) (bool, error) {
	ok, err := en.e.Enforce(withoutResourceContext, pluginID, string(typ))
	if err != nil {
		return false, fmt.Errorf("withoutResource privilege check for %q/%q: %w", pluginID, typ, err)
	}
	return ok, nil
}

// MissingRequired returns, in sorted order, the required privilege kinds the
// plugin was NOT granted. An empty result means every required kind is granted.
// It is the kind-existence over-approximation: it ignores targets (the
// withoutResource check -- target absence is intrinsic to the check, not a
// startup artifact) and is sound precisely because the policy is allow-only.
func (en *Enforcer) MissingRequired(pluginID string, required []Type) ([]Type, error) {
	var missing []Type
	for _, k := range required {
		ok, err := en.CheckTypeGranted(pluginID, k)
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
func (en *Enforcer) CheckStartupGate(pluginID string, required []Type) error {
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
// CheckTypeGranted (the same query the startup gate uses), not a coincidence of
// the current privilege set.
func (en *Enforcer) CheckCall(pluginID string, typ Type, target string) (bool, error) {
	if !HasResource(typ) {
		return en.CheckTypeGranted(pluginID, typ)
	}
	// Subset-matched kinds (OutboundConnection) use the subset family (r3/p3/m3),
	// which matches the target by IdentitySubset; every other with-resource kind
	// uses the default-chain identity family (r/p/m).
	enforceCtx := withResourceContext
	if UsesSubsetMatch(typ) {
		enforceCtx = subsetMatchContext
	}
	ok, err := en.e.Enforce(enforceCtx, pluginID, target, string(typ))
	if err != nil {
		return false, fmt.Errorf("withResource privilege check for %q/%q target %q: %w", pluginID, typ, target, err)
	}
	return ok, nil
}
