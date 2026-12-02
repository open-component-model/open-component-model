package legacy

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"net/http"
	"slices"
	"strings"

	odgv2 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/odg/v2"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/auth"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/service"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/triage"
)

// The states of a feature (features/__init__.py, FeatureStates).
const (
	featureAvailable   = "available"
	featureUnavailable = "unavailable"
)

// hiddenExtension is the extension of odg-core whose configuration makes the dashboard
// show the SBOM download, which calls a route this service does not provide. No scanner
// is ever reported under a name the dashboard could take for it.
const hiddenExtension = "sbomgenerator"

// feature is one entry of the features list: its name, its state and what the feature
// class of odg-core serialises beside them.
type feature map[string]any

func newFeature(name, state string, more map[string]any) feature {
	f := feature{"name": name, "state": state}
	for member, v := range more {
		f[member] = v
	}
	return f
}

// features serves GET /features (features/__init__.py, class Features): the features of
// odg-core with their state. What the new model serves is available, with the
// configuration the dashboard reads from it; everything whose routes are not provided
// is unavailable, which hides the parts of the dashboard that would call them.
//
// No feature says anything about authentication: odg-core has none (its dashboard reads
// how to log in from /auth/configs, which is why that route needs no credentials and
// this one does), and the ported dashboard reads none. A service that runs with
// authentication turned off serves this route to everybody, as odg-core does when it is
// started with --shortcut-auth, and lists the same features.
//
// The parameter tenant selects whose scan policies the listed repositories are of.
func (a *API) features(r *http.Request, in *request) (answer, error) {
	ctx := r.Context()
	policy, err := a.policy(ctx)
	if err != nil {
		return answer{}, err
	}
	findingConfigs, err := triage.MarshalFeatures(policy.Findings)
	if err != nil {
		return answer{}, err
	}
	scanners, err := a.services.Scanners.List(ctx, in.principal)
	if err != nil {
		return answer{}, err
	}
	extensions := map[string]any{}
	for _, scanner := range scanners {
		if strings.NewReplacer("-", "", "_", "").Replace(strings.ToLower(scanner.Name)) == hiddenExtension {
			continue
		}
		extensions[scanner.Name] = map[string]any{"enabled": true}
	}
	repositories, err := a.repositoryConfigs(ctx, in.principal)
	if err != nil {
		return answer{}, err
	}

	return jsonAnswer(http.StatusOK, map[string]any{"features": []feature{
		newFeature("addressbook", featureUnavailable, nil),
		newFeature("cluster-access", featureAvailable, map[string]any{"namespace": nil, "kubeconfig_path": nil}),
		newFeature("delivery-db", featureAvailable, nil),
		newFeature("dora", featureUnavailable, nil),
		newFeature("extensions-configuration", featureAvailable, map[string]any{"extensions_cfg": extensions}),
		newFeature("finding-configurations", featureAvailable, map[string]any{"finding_cfgs": jsontext.Value(findingConfigs)}),
		newFeature("licenses", featureUnavailable, map[string]any{"licenses": []string{}}),
		newFeature("ocm-repository-cfgs", featureAvailable, map[string]any{"ocm_repository_cfgs": repositories}),
		newFeature("profiles", featureUnavailable, map[string]any{"profiles": []string{}}),
		newFeature("special-components", featureUnavailable, map[string]any{"specialComponents": []any{}}),
		newFeature("sprints", featureUnavailable, nil),
		newFeature("tests", featureUnavailable, map[string]any{"components_with_tests": []any{}}),
		newFeature("upgrade-prs", featureUnavailable, nil),
	}})
}

// profiles serves GET /profiles (features/__init__.py, class Profiles). There are no
// profiles.
func (a *API) profiles(*http.Request, *request) (answer, error) {
	return jsonAnswer(http.StatusOK, map[string]any{"profiles": []string{}})
}

// repositoryConfig is an OCM repository as the ocm-repository-cfgs feature lists it
// (lookups.py, OciOcmRepositoryCfg, with the repositories it resolves to). A repository
// of a scan policy serves every component in every version: it has no prefixes, no
// component filter and no labels.
type repositoryConfig struct {
	Type            string   `json:"type"`
	Repository      string   `json:"repository"`
	Prefix          *string  `json:"prefix"`
	Prefixes        []string `json:"prefixes"`
	ComponentFilter *string  `json:"component_filter"`
	Labels          *string  `json:"labels"`
	VersionFilter   string   `json:"version_filter"`
	Repositories    []string `json:"repositories"`
}

// repositoryConfigs returns one entry per distinct OCI repository of the scan policies
// the principal sees, sorted.
func (a *API) repositoryConfigs(ctx context.Context, p auth.Principal) ([]repositoryConfig, error) {
	policies, err := a.policies(ctx, p)
	if err != nil {
		return nil, err
	}
	var urls []string
	for i := range policies {
		if url := repositoryURL(policies[i].repository); url != "" {
			urls = append(urls, url)
		}
	}
	slices.Sort(urls)
	configs := []repositoryConfig{}
	for _, url := range slices.Compact(urls) {
		configs = append(configs, repositoryConfig{
			Type: "oci", Repository: url, Prefixes: []string{}, VersionFilter: "any", Repositories: []string{url},
		})
	}
	return configs, nil
}

// repositoryURL returns the URL odg-core names an OCI repository by: its base URL and
// sub path. It is empty for a repository that is no registry.
func repositoryURL(specification jsontext.Value) string {
	var repository struct {
		BaseURL string `json:"baseUrl"`
		SubPath string `json:"subPath"`
	}
	if err := json.Unmarshal(specification, &repository); err != nil || repository.BaseURL == "" {
		return ""
	}
	url := strings.TrimRight(repository.BaseURL, "/")
	if sub := strings.Trim(repository.SubPath, "/"); sub != "" {
		url += "/" + sub
	}
	return url
}

// policyRepository is what the component routes need of a scan policy.
type policyRepository struct {
	component  string
	repository jsontext.Value
	policy     *store.Policy
}

// policies returns the scan policies the principal sees with the component and the
// repository of each. A principal no role lets read policies sees none.
func (a *API) policies(ctx context.Context, p auth.Principal) ([]policyRepository, error) {
	var listed []policyRepository
	page := store.Page{Size: store.MaxPageSize}
	for {
		policies, next, err := a.services.Policies.List(ctx, p, service.PolicyFilter{}, page)
		if errors.Is(err, service.ErrPermissionDenied) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		for i := range policies {
			var spec odgv2.ScanPolicySpec
			if err := json.Unmarshal(policies[i].Spec, &spec); err != nil {
				// A stored specification that cannot be read names no repository.
				continue
			}
			listed = append(listed, policyRepository{component: spec.Component, repository: spec.Repository, policy: &policies[i]})
		}
		if next == "" {
			return listed, nil
		}
		page.Token = next
	}
}
