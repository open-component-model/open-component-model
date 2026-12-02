package legacymodel_test

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/importer/legacymodel"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/triage"
)

const envelopeArtefact = `{"component_name":"example.org/app","component_version":"1.2.0","artefact_kind":"resource",` +
	`"artefact":{"artefact_name":"image","artefact_version":"1.2.0","artefact_type":"ociImage","artefact_extra_id":{"os":"linux"}},` +
	`"references":[{"component_name":"example.org/other"}]}`

func TestReadEnvelope(t *testing.T) {
	now := time.Date(2026, 12, 2, 9, 30, 0, 0, time.UTC)

	t.Run("an envelope is the entry a row of odg-core holds", func(t *testing.T) {
		read, err := legacymodel.ReadEnvelope(jsontext.Value(`{"artefact":`+envelopeArtefact+`,
			"meta":{"datasource":"bdba","type":"finding/vulnerability","creation_date":"2026-11-01T10:00:00","more":"is ignored"},
			"data":{"severity":"HIGH","package_name":"openssl","package_version":"1.1.1","cve":"CVE-2024-0001","cvss_score":7.5},
			"discovery_date":"2026-10-30T23:00:00","allowed_processing_time":"2592000s","tenant":"team-a"}`), now)
		require.NoError(t, err)
		require.NotNil(t, read.Tenant)
		assert.Equal(t, "team-a", *read.Tenant)
		assert.Empty(t, read.ID)
		assert.Equal(t, "2592000s", read.AllowedProcessingTime)
		require.Len(t, read.Artefact.References, 1, "the artefact is kept as it was sent")

		finding, err := read.Finding()
		require.NoError(t, err)
		assert.Equal(t, scan.Resource{
			ComponentName: "example.org/app", ComponentVersion: "1.2.0", Name: "image", Version: "1.2.0", Type: "ociImage",
			ExtraIdentity: map[string]string{"os": "linux"}, Kind: scan.KindResource,
		}, finding.Resource)
		assert.Equal(t, "bdba", finding.Datasource)
		assert.Equal(t, "openssl|1.1.1|CVE-2024-0001", finding.Key)
		assert.True(t, time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC).Equal(finding.FirstSeenAt))
		assert.True(t, now.Equal(finding.LastSeenAt), "an entry without last update was written now")
		assert.True(t, time.Date(2026, 10, 30, 0, 0, 0, 0, time.UTC).Equal(finding.DiscoveredAt))

		// The same entry as a row has the same key: references are no part of a row.
		row := legacymodel.Entry{
			ID: "0123456789abcdef0123456789abcdef", Type: read.Type, Datasource: read.Datasource,
			ComponentName: "example.org/app", ComponentVersion: "1.2.0", ArtefactKind: "resource",
			ArtefactName: "image", ArtefactVersion: "1.2.0", ArtefactType: "ociImage",
			ExtraIdentity: jsontext.Value(`{"os": "linux"}`), Data: read.Data,
		}
		rowKey, err := row.Key()
		require.NoError(t, err)
		readKey, err := read.Key()
		require.NoError(t, err)
		assert.Equal(t, rowKey, readKey)
	})

	t.Run("what it leaves out", func(t *testing.T) {
		read, err := legacymodel.ReadEnvelope(jsontext.Value(`{"artefact":{},"meta":{"datasource":"x","type":"meta/artefact_scan_info"}}`), now)
		require.NoError(t, err)
		assert.Nil(t, read.Tenant)
		assert.Equal(t, triage.ScopeGlobal, read.Scope())
		assert.JSONEq(t, `{}`, string(read.Data))
		assert.True(t, now.Equal(read.Created()))
		var meta legacymodel.Metadata
		require.NoError(t, json.Unmarshal(read.Meta, &meta))
		require.NotNil(t, meta.CreationDate)
		require.NotNil(t, meta.LastUpdate)
		assert.Equal(t, legacymodel.FormatTime(now), *meta.CreationDate)
		assert.Equal(t, *meta.CreationDate, *meta.LastUpdate)
		assert.JSONEq(t, "null", string(meta.Responsibles))
		info, err := read.ScanInfo()
		require.NoError(t, err)
		assert.True(t, now.Equal(info.At))
	})

	t.Run("what is no envelope", func(t *testing.T) {
		for name, document := range map[string]string{
			"a member odg-core does not have": `{"artefact":{},"meta":{"datasource":"x","type":"y"},"id":"1"}`,
			"no artefact":                     `{"meta":{"datasource":"x","type":"y"}}`,
			"no meta":                         `{"artefact":{}}`,
			"no type":                         `{"artefact":{},"meta":{"datasource":"x"}}`,
			"no datasource":                   `{"artefact":{},"meta":{"type":"y"}}`,
			"a creation date that is none":    `{"artefact":{},"meta":{"datasource":"x","type":"y","creation_date":"soon"}}`,
			"a last update that is none":      `{"artefact":{},"meta":{"datasource":"x","type":"y","last_update":"soon"}}`,
			"a discovery date that is none":   `{"artefact":{},"meta":{"datasource":"x","type":"y"},"discovery_date":"soon"}`,
			"a tenant that is no text":        `{"artefact":{},"meta":{"datasource":"x","type":"y"},"tenant":7}`,
			"an artefact that is none":        `{"artefact":"img","meta":{"datasource":"x","type":"y"}}`,
		} {
			_, err := legacymodel.ReadEnvelope(jsontext.Value(document), now)
			require.Error(t, err, name)
		}
	})
}

func TestStoredEnvelope(t *testing.T) {
	entry := usage(t, "structure_info", "bdba", map[string]any{"package_name": "openssl", "package_version": "1.1.1"})
	kept, err := entry.Kept()
	require.NoError(t, err)
	assert.Len(t, kept.ID, 64)
	assert.Equal(t, "structure_info", kept.Type)
	assert.Equal(t, "example.org/app", kept.ComponentName)

	envelope, err := legacymodel.StoredEnvelope(kept.Artefact, jsontext.Value(`{"datasource":"bdba","type":"structure_info"}`), kept.Data)
	require.NoError(t, err)
	assert.Empty(t, envelope.Tenant)
	assert.NotNil(t, envelope.Artefact.References, "odg-core writes the list of references, also an empty one")
	require.NotNil(t, envelope.Artefact.Artefact)
	assert.NotNil(t, envelope.Artefact.Artefact.ExtraID)
	assert.Equal(t, "image", *envelope.Artefact.Artefact.Name)
	assert.JSONEq(t, "null", string(envelope.Meta.Responsibles))

	of := legacymodel.ArtefactOf(&scan.Resource{ComponentName: "c", Name: "a", Type: "t"})
	assert.Equal(t, scan.KindResource, *of.ArtefactKind)
	assert.Nil(t, of.ComponentVersion)
	assert.Empty(t, of.Local().ExtraID)
	assert.Equal(t, "2026-11-01T10:00:00.5Z", legacymodel.FormatTime(time.Date(2026, 11, 1, 11, 0, 0, 500000000, time.FixedZone("CET", 3600))))
}
