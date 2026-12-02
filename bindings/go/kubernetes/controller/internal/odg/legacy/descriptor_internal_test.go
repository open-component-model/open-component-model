package legacy

import (
	"encoding/json/jsontext"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v2 "ocm.software/open-component-model/bindings/go/descriptor/v2"
	"ocm.software/open-component-model/bindings/go/plugin/manager/registries/plugins"
	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
)

// TestADescriptorAsOdgCoreWritesIt pins that every member odg-core writes of a
// component, a resource, a source, a component reference and a label is written, also
// when the descriptor leaves it out: clients read them without asking whether they are
// there.
func TestADescriptorAsOdgCoreWritesIt(t *testing.T) {
	access := &ocmruntime.Raw{Type: ocmruntime.NewVersionedType("OCIImage", "v1"), Data: []byte(`{"type":"OCIImage/v1","imageReference":"ghcr.io/acme/img:1"}`)}

	t.Run("what a descriptor leaves out has the default of odg-core", func(t *testing.T) {
		written, err := plugins.MarshalJSON(wireDescriptorOf(&v2.Descriptor{
			Meta: v2.Meta{Version: "v2"},
			Component: v2.Component{
				ComponentMeta: v2.ComponentMeta{ObjectMeta: v2.ObjectMeta{Name: "example.org/app", Version: "1.0.0"}},
				Provider:      "example.org",
				Resources: []v2.Resource{{
					ElementMeta: v2.ElementMeta{ObjectMeta: v2.ObjectMeta{Name: "img", Version: "1.0.0"}},
					Type:        "ociImage", Relation: v2.ExternalRelation, Access: access,
				}},
				Sources: []v2.Source{{ElementMeta: v2.ElementMeta{ObjectMeta: v2.ObjectMeta{Name: "src"}}, Type: "git", Access: access}},
				References: []v2.Reference{{
					ElementMeta: v2.ElementMeta{ObjectMeta: v2.ObjectMeta{Name: "lib", Version: "2.0.0"}}, Component: "example.org/lib",
				}},
			},
		}))
		require.NoError(t, err)
		assert.JSONEq(t, `{
			"meta": {"schemaVersion": "v2"},
			"component": {
				"name": "example.org/app", "version": "1.0.0", "provider": "example.org",
				"repositoryContexts": [], "labels": [], "creationTime": null,
				"resources": [{
					"name": "img", "version": "1.0.0", "type": "ociImage", "relation": "external",
					"access": {"type": "OCIImage/v1", "imageReference": "ghcr.io/acme/img:1"},
					"digest": null, "extraIdentity": {}, "labels": [], "srcRefs": []
				}],
				"sources": [{
					"name": "src", "version": null, "type": "git",
					"access": {"type": "OCIImage/v1", "imageReference": "ghcr.io/acme/img:1"},
					"extraIdentity": {}, "labels": []
				}],
				"componentReferences": [{
					"name": "lib", "componentName": "example.org/lib", "version": "2.0.0", "digest": null, "extraIdentity": {}, "labels": []
				}]
			},
			"signatures": [], "nestedDigests": []
		}`, string(written))
	})

	t.Run("what a descriptor says is written as it says it", func(t *testing.T) {
		digest := v2.Digest{HashAlgorithm: "SHA-256", NormalisationAlgorithm: "ociArtifactDigest/v1", Value: "abc"}
		labels := []v2.Label{
			{Name: "plain", Value: jsontext.Value(`"text"`)},
			{Name: "signed", Value: jsontext.Value(`{"a":[1,2]}`), Version: "v1", Signing: true},
		}
		written, err := plugins.MarshalJSON(wireComponentOf(&v2.Component{
			ComponentMeta: v2.ComponentMeta{ObjectMeta: v2.ObjectMeta{Name: "example.org/app", Version: "1.0.0", Labels: labels[:1]}, CreationTime: "2026-12-01T10:00:00Z"},
			Provider:      "example.org",
			Resources: []v2.Resource{{
				ElementMeta: v2.ElementMeta{
					ObjectMeta:    v2.ObjectMeta{Name: "img", Version: "1.0.0", Labels: labels},
					ExtraIdentity: ocmruntime.Identity{"architecture": "amd64"},
				},
				Type: "ociImage", Relation: v2.LocalRelation, Access: access, Digest: &digest,
				SourceRefs: []v2.SourceRef{{IdentitySelector: map[string]string{"name": "src"}}},
			}},
			References: []v2.Reference{{
				ElementMeta: v2.ElementMeta{ObjectMeta: v2.ObjectMeta{Name: "lib", Version: "2.0.0"}, ExtraIdentity: ocmruntime.Identity{"flavour": "slim"}},
				Component:   "example.org/lib", Digest: digest,
			}},
		}))
		require.NoError(t, err)
		assert.JSONEq(t, `{
			"name": "example.org/app", "version": "1.0.0", "provider": "example.org", "repositoryContexts": [],
			"labels": [{"name": "plain", "value": "text", "version": null, "signing": false}],
			"creationTime": "2026-12-01T10:00:00Z",
			"resources": [{
				"name": "img", "version": "1.0.0", "type": "ociImage", "relation": "local",
				"access": {"type": "OCIImage/v1", "imageReference": "ghcr.io/acme/img:1"},
				"digest": {"hashAlgorithm": "SHA-256", "normalisationAlgorithm": "ociArtifactDigest/v1", "value": "abc"},
				"extraIdentity": {"architecture": "amd64"},
				"labels": [
					{"name": "plain", "value": "text", "version": null, "signing": false},
					{"name": "signed", "value": {"a": [1, 2]}, "version": "v1", "signing": true}
				],
				"srcRefs": [{"identitySelector": {"name": "src"}, "labels": []}]
			}],
			"sources": [],
			"componentReferences": [{
				"name": "lib", "componentName": "example.org/lib", "version": "2.0.0",
				"digest": {"hashAlgorithm": "SHA-256", "normalisationAlgorithm": "ociArtifactDigest/v1", "value": "abc"},
				"extraIdentity": {"flavour": "slim"}, "labels": []
			}]
		}`, string(written))
	})
}
