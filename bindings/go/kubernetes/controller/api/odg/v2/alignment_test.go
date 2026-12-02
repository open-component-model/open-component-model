package odgv2_test

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	odgv2 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/odg/v2"
	odgv1alpha1 "ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/spec/config/v1alpha1"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/triage"
)

func names[T ~string](values ...T) []string {
	out := make([]string, len(values))
	for i, value := range values {
		out[i] = string(value)
	}
	slices.Sort(out)
	return out
}

// TestEnumsAreTheValuesOfTheService: the literals of the contract are the ones the
// libraries and the store use, so that the service answers with what it holds and never
// has to translate. A value that is added on one side fails here until the other
// follows.
func TestEnumsAreTheValuesOfTheService(t *testing.T) {
	doc := contract(t)
	tests := []struct {
		schema string
		want   []string
	}{
		{"ScanMode", names(scan.ModeBinary, scan.ModeSBOM, scan.ModeSBOMWithBinaryFallback)},
		{"Priority", names(
			store.PriorityLow.String(), store.PriorityMedium.String(), store.PriorityHigh.String(), store.PriorityCritical.String(),
		)},
		{"TaskKind", names(store.TaskResolve, store.TaskContent, store.TaskMatch, store.TaskWriteback)},
		{"TaskState", names(store.TaskPending, store.TaskRunning, store.TaskWaiting, store.TaskFailed)},
		{"TaskCause", names(
			store.CauseExpansion, store.CauseResolve, store.CauseRematch, store.CauseResync,
			store.CauseChangeFeed, store.CauseTrigger, store.CauseRetry, store.CauseWriteback,
		)},
		{"ScanKind", names(store.ScanKindContent, store.ScanKindMatch, store.ScanKindPush, store.ScanKindUpload)},
		{"ScanStatus", names(store.ScanSucceeded, store.ScanFailed, store.ScanSkipped)},
		{"OperationKind", names(store.OperationTriagePolicyActivation, store.OperationLegacyImport, store.OperationRematchWave)},
		{"OperationState", names(
			store.OperationPending, store.OperationRunning, store.OperationSucceeded, store.OperationFailed, store.OperationSuperseded,
		)},
		{"AssessmentState", names(store.AssessmentOpen, store.AssessmentResolved)},
		{"RescoringScope", names(triage.ScopeGlobal, triage.ScopeComponent, triage.ScopeArtefact, triage.ScopeSingle)},
		{"ExternalMeaning", names(triage.ExternalOpen, triage.ExternalNotAffected, triage.ExternalFixed, triage.ExternalSuppressed)},
		{"Role", names(odgv1alpha1.AccessRoles()...)},
		{"ResourceKind", names(scan.KindResource, scan.KindSource, scan.KindRuntime)},
	}
	for _, tt := range tests {
		t.Run(tt.schema, func(t *testing.T) {
			require.Equal(t, tt.want, stringSet(t, doc.schema(t, tt.schema)["enum"], tt.schema))
		})
	}

	t.Run("the kind of artefact of a rescoring", func(t *testing.T) {
		kind := object(t, object(t, doc.schema(t, "RescoringResource")["properties"], "properties")["kind"], "kind")
		require.Equal(t, names(scan.KindResource, scan.KindSource, scan.KindRuntime), stringSet(t, kind["enum"], "kind"))
	})

	t.Run("the kinds of input of a scan", func(t *testing.T) {
		for _, schema := range []string{"Scan", "Scanner"} {
			member := map[string]string{"Scan": "target", "Scanner": "target_kinds"}[schema]
			description := object(t, object(t, doc.schema(t, schema)["properties"], schema)[member], member)["description"]
			for _, kind := range names(scan.TargetKindSBOM, scan.TargetKindOCILayout, scan.TargetKindArchive, scan.TargetKindFile) {
				require.Containsf(t, description, "`"+kind+"`", "%s.%s", schema, member)
			}
		}
	})
}

// TestPagingIsThatOfTheStore: the bounds of a page are the ones the store applies.
func TestPagingIsThatOfTheStore(t *testing.T) {
	schema := object(t, object(t, contract(t).components(t, "parameters")["PageSize"], "PageSize")["schema"], "schema")
	require.EqualValues(t, store.DefaultPageSize, schema["default"])
	require.EqualValues(t, store.MaxPageSize, schema["maximum"])
	require.EqualValues(t, 1, schema["minimum"])
}

// TestEventKindsAreDocumented: the kinds of events are no enum, because the history may
// gain kinds; every kind the store writes is described all the same, and so is every
// cause of an assessment.
func TestEventKindsAreDocumented(t *testing.T) {
	description, _ := object(t, object(t, contract(t).schema(t, "Event")["properties"], "Event")["kind"], "kind")["description"].(string)
	for _, kind := range []string{
		store.EventFindingOpened, store.EventFindingChanged, store.EventFindingResolved, store.EventFindingReopened,
		store.EventFindingDeleted, store.EventAssessmentChanged, store.EventExternalAssessmentChanged,
		store.EventRescoringCreated, store.EventRescoringRevoked, store.EventScanPolicyPut, store.EventScanPolicyDeleted,
		store.EventTriagePolicyActivated, store.EventScanTaskTriggered, store.EventScanTaskPriorityChanged,
		store.EventScanTaskRetried, store.EventScanTaskDeleted, store.EventMetadataPut, store.EventMetadataDeleted,
		store.EventAuthLogin, store.EventAuthLogout, store.EventImportLegacyEffective,
		store.EventOperationCreated, store.EventOperationFinished,
	} {
		require.Contains(t, description, "`"+kind+"`")
	}
	for _, cause := range names(
		store.AssessScan, store.AssessLink, store.AssessRescoring, store.AssessPolicy,
		store.AssessUpload, store.AssessExternal, store.AssessDelete,
	) {
		require.Contains(t, description, "`"+cause+"`")
	}
}

// TestGeneratedConstantsConvert: the generated enum types convert from the types of the
// service without a table.
func TestGeneratedConstantsConvert(t *testing.T) {
	require.Equal(t, odgv2.ScanModeBinary, odgv2.ScanMode(scan.DefaultMode), "the default mode of the contract is that of the library")
	require.Equal(t, odgv2.PriorityCritical, odgv2.Priority(store.PriorityCritical.String()))
	require.Equal(t, odgv2.TaskKindResolve, odgv2.TaskKind(store.TaskResolve))
	require.Equal(t, odgv2.TaskStateWaiting, odgv2.TaskState(store.TaskWaiting))
	require.Equal(t, odgv2.OperationStateSuperseded, odgv2.OperationState(store.OperationSuperseded))
	require.Equal(t, odgv2.RescoringScopeArtefact, odgv2.RescoringScope(triage.ScopeArtefact))
	require.Equal(t, odgv2.ExternalMeaningNotAffected, odgv2.ExternalMeaning(triage.ExternalNotAffected))

	spec := contract(t).schema(t, "ScanPolicySpec")
	mode := object(t, object(t, spec["properties"], "properties")["mode"], "mode")
	require.EqualValues(t, scan.DefaultMode, mode["default"])
}
