package transfer

// ScopeName is the instrumentation scope of the tracer of this package.

const ScopeName = "ocm.software/open-component-model/bindings/go/transfer"

// Span names and span attribute keys of building a transfer graph definition.
const (
	SpanBuildGraphDefinition = "Transfer.BuildGraphDefinition"
	SpanCollectTransferRoots = "Transfer.CollectTransferRoots"
	SpanResolveMapping       = "Transfer.ResolveMapping"

	AttrMappings   = "ocm.transfer.mappings"
	AttrRoots      = "ocm.transfer.roots"
	AttrComponents = "ocm.transfer.components"
)
