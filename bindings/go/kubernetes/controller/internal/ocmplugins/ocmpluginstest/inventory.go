// Package ocmpluginstest lists what a plugin manager has registered. The tests that pin
// the plugin set of the Open Delivery Gear service and of the controller compare such
// lists, so a plugin that moves between the two shows up as a changed line.
package ocmpluginstest

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	extractv1alpha1 "ocm.software/open-component-model/bindings/go/configuration/extract/v1alpha1/spec"
	helmaccess "ocm.software/open-component-model/bindings/go/helm/spec/access"
	"ocm.software/open-component-model/bindings/go/plugin/manager"
	"ocm.software/open-component-model/bindings/go/runtime"
)

// module is cut off the Go types of an inventory line.
const module = "ocm.software/open-component-model/bindings/go/"

// Inventory returns one line per registry and type the plugin manager serves from a
// built-in plugin, sorted: "<registry> <type> <Go type of what serves it>". Aliases are
// lines of their own.
//
// The registries of digest processors and blob transformers cannot list their types.
// They are asked for every resource access type, for the Helm access types (the Helm
// digest processor is the one plugin that is not a resource repository as well) and for
// the configuration types of blob extraction.
func Inventory(tb testing.TB, pm *manager.PluginManager) []string {
	tb.Helper()
	ctx := tb.Context()

	var lines []string
	add := func(registry string, typ runtime.Type, served any) {
		lines = append(lines, fmt.Sprintf("%s %s %s", registry, typ, goType(served)))
	}
	prototypes := func(registry string, scheme *runtime.Scheme) {
		for _, typ := range types(scheme) {
			prototype, err := scheme.NewObject(typ)
			if err != nil {
				tb.Fatalf("%s: no prototype for the registered type %s: %v", registry, typ, err)
			}
			add(registry, typ, prototype)
		}
	}

	prototypes("component-version-repository", pm.ComponentVersionRepositoryRegistry.GetComponentVersionRepositoryScheme())
	prototypes("component-lister", pm.ComponentListerRegistry.GetComponentVersionRepositoryScheme())
	prototypes("input", pm.InputRegistry.InputRepositoryScheme())
	prototypes("credential-plugin", pm.CredentialPluginRegistry.Scheme())
	prototypes("credential-type", pm.CredentialTypeRegistry.GetCredentialTypeScheme())
	prototypes("consumer-identity-type", pm.CredentialTypeRegistry.GetConsumerIdentityTypeScheme())

	resourceTypes := types(pm.ResourcePluginRegistry.ResourceScheme())
	for _, typ := range resourceTypes {
		plugin, err := pm.ResourcePluginRegistry.GetResourcePlugin(ctx, &runtime.Raw{Type: typ})
		if err != nil {
			tb.Fatalf("resource: no plugin for the registered type %s: %v", typ, err)
		}
		add("resource", typ, plugin)
	}

	for _, typ := range union(resourceTypes, types(helmaccess.Scheme)) {
		if plugin, err := pm.DigestProcessorRegistry.GetPlugin(ctx, &runtime.Raw{Type: typ}); err == nil {
			add("digest-processor", typ, plugin)
		}
	}

	for _, typ := range types(extractv1alpha1.Scheme) {
		if plugin, err := pm.BlobTransformerRegistry.GetPlugin(ctx, &runtime.Raw{Type: typ}); err == nil {
			add("blob-transformer", typ, plugin)
		}
	}

	for _, typ := range types(pm.SigningRegistry.ResourceScheme()) {
		plugin, err := pm.SigningRegistry.GetPlugin(ctx, &runtime.Raw{Type: typ})
		if err != nil {
			tb.Fatalf("signing-handler: no plugin for the registered type %s: %v", typ, err)
		}
		add("signing-handler", typ, plugin)
	}

	credentialRepositories := pm.CredentialRepositoryRegistry.RepositoryScheme()
	for _, typ := range types(credentialRepositories) {
		prototype, err := credentialRepositories.NewObject(typ)
		if err != nil {
			tb.Fatalf("credential-repository: no prototype for the registered type %s: %v", typ, err)
		}
		plugin, err := pm.CredentialRepositoryRegistry.GetPlugin(ctx, prototype)
		if err != nil {
			tb.Fatalf("credential-repository: no plugin for the registered type %s: %v", typ, err)
		}
		add("credential-repository", typ, plugin)
	}
	// Which consumer identities fall back to a credential repository (a docker config
	// for registries) when the configuration has no credentials for them.
	for _, typ := range types(pm.CredentialTypeRegistry.GetConsumerIdentityTypeScheme()) {
		if plugin, err := pm.CredentialRepositoryRegistry.GetRepositoryPlugin(ctx, &runtime.Raw{Type: typ}); err == nil {
			add("credential-repository-for-consumer", typ, plugin)
		}
	}

	slices.Sort(lines)
	return lines
}

// types returns every type of a scheme, aliases included, sorted.
func types(scheme *runtime.Scheme) []runtime.Type {
	var all []runtime.Type
	for typ, aliases := range scheme.GetTypes() {
		all = append(all, typ)
		all = append(all, aliases...)
	}
	slices.SortFunc(all, runtime.CompareTypesLexicographically)
	return slices.Compact(all)
}

func union(a, b []runtime.Type) []runtime.Type {
	all := slices.Concat(a, b)
	slices.SortFunc(all, runtime.CompareTypesLexicographically)
	return slices.Compact(all)
}

// goType names the Go type of v with its package path below the module, so two types
// of the same name in different bindings stay apart.
func goType(v any) string {
	t := reflect.TypeOf(v)
	pointers := ""
	for t.Kind() == reflect.Pointer {
		pointers += "*"
		t = t.Elem()
	}
	return pointers + strings.TrimPrefix(t.PkgPath(), module) + "." + t.Name()
}
