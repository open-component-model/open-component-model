package cache

import (
	"context"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// ScopeName is the instrumentation scope of the tracer of this package.
const ScopeName = "ocm.software/open-component-model/bindings/go/oci/cache"

// Values of [AttrCacheResult].
const (
	// ResultHit means the blob or descriptor was served from the cache.
	ResultHit = "hit"
	// ResultMiss means the blob or descriptor was admitted and fetched from
	// upstream.
	ResultMiss = "miss"
	// ResultBypass means the cache did not admit the blob, by
	// [Options.Accept] or by [Options.MaxBlobSize].
	ResultBypass = "bypass"
)

// Span names and span attribute keys.
const (
	SpanBlobFetch        = "BlobCache.Fetch"
	SpanReferenceResolve = "ReferenceCache.Resolve"

	// AttrCacheResult is [ResultHit], [ResultMiss] or [ResultBypass].
	AttrCacheResult  = "cache.result"
	AttrOCIDigest    = "ocm.oci.digest"
	AttrOCIMediaType = "ocm.oci.media_type"
)

// setResult sets [AttrCacheResult] on the span in ctx.
func setResult(ctx context.Context, result string) {
	trace.SpanFromContext(ctx).SetAttributes(attribute.String(AttrCacheResult, result))
}
