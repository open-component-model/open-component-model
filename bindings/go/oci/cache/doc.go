// Package cache provides two disk-backed, TTL+LRU caches that layer
// on top of an oras [*remote.Repository] via [CachedStore] (see [Wrap]):
//
//   - [BlobCache] keys cached blobs by digest and stores each blob as
//     a file under `<Options.Dir>/blobs/<algo>/<hex>`. Its primary
//     consumer is [BlobCache.Fetch], which mirrors the oras-go
//     internal/cas/proxy.go pattern: the first Fetch of a descriptor
//     reads from upstream and tees the bytes to disk; subsequent
//     Fetches for the same digest serve the on-disk file. Push, Tag,
//     Resolve, FetchReference, and Exists on the wrapping
//     [CachedStore] are pure passthroughs.
//
//   - [ReferenceCache] keys cached resolves by (namespace, reference)
//     so two repositories that happen to share a short reference
//     (e.g. the tag "v1") cannot collide. Each namespace's entries
//     are persisted to its own file under
//     `<Options.Dir>/refs/<sha256(namespace)>.json`; the SHA-256
//     digest is used purely to derive a compact, collision-free
//     filename — the canonical namespace string is stored inside the
//     snapshot body so a reseed recovers the exact key without
//     trusting the filename to preserve it.
//
// Both caches share an [Options] struct so a caller can configure
// limits once and instantiate either or both. The blob-only fields
// ([Options.MaxBlobSize] and [Options.Accept]) are ignored by
// [ReferenceCache].
//
// Credential scoping:
//
//   - [ScopeKey] returns a short, filesystem-safe hash of the
//     (registry identity, credential) pair. Callers that share a
//     cache directory across multiple credential sets should compose
//     [Options.Dir] with the [ScopeKey] so tag→descriptor mappings
//     resolved under one credential cannot leak into another. The
//     content-addressed [BlobCache] does not need this scoping
//     because blobs are identified by digest, but the tag-mutable
//     [ReferenceCache] does — see the provider package for the
//     canonical wiring. As a consequence, under
//     [RemotePolicyIfNotPresent] whoever knows a digest gets a cached
//     blob. Under [RemotePolicyAlways] a [BlobCache] hit additionally
//     requires that the caller's repository served the blob before
//     and still allows access to it.
//
// Scope and intent:
//
//   - [BlobCache] is intentionally narrow: by default it only caches
//     OCI/Docker manifests and OCM component-descriptor blobs
//     (configurable via [Options.Accept]). Layer blobs and arbitrary
//     octet streams are not cached so disk usage stays bounded by
//     descriptor metadata size.
//
//   - [ReferenceCache] is unconditional within its namespace: every
//     successful upstream resolve is recorded.
//
// Lifecycle and isolation:
//
//   - Each cache owns one or more subdirectories of [Options.Dir]
//     ([BlobCache]: `blobs/`, under [RemotePolicyAlways] also
//     `served/refs/`; [ReferenceCache]: `refs/`). Sharing the
//     same Dir between both caches is therefore safe; they do not
//     collide on the filesystem.
//   - Cache directories are persistent: callers should pass a stable
//     path so a future run with the same Dir reuses the existing
//     content. Neither cache provides a Close method; both reseed
//     their LRUs from the on-disk state on construction.
//   - Eviction (LRU overflow or TTL expiry) deletes the on-disk file
//     for blobs and rewrites/removes the per-namespace snapshot for
//     references.
//   - All public methods are safe for concurrent use.
//   - Concurrent misses are not collapsed. When several callers miss
//     the same entry at the same time, each one calls its own upstream
//     with its own context. Sharing one call would tie the callers
//     together: they would all depend on the context, client and
//     credentials of whoever started it, and fail or hang with it.
//   - This has a cost, but only until the entry is cached. N callers
//     that miss at the same time send N upstream requests, and a
//     registry with a pull limit counts each of them. Each caller
//     also holds its own copy of the blob in memory, at most
//     [Options.MaxBlobSize] and in practice a few KB for a manifest.
//   - The first caller to finish writes the blob to disk and the
//     others skip the write if they see it there. If two do write the
//     same digest, both rename a complete file with identical content
//     into place, so either result is valid.
//
// Integrity:
//
//   - [BlobCache] verifies content on the cache-miss path by fetching
//     via [content.FetchAll], which streams the upstream reader
//     through a [content.VerifyReader] and rejects bytes that do not
//     hash to the descriptor's digest. Only verified bytes are
//     persisted to disk and served to callers.
//   - On a cache hit the bytes are already keyed by digest under a
//     directory owned by this process; the file's identity is trusted
//     without a re-hash.
//   - [ReferenceCache] trusts upstream's resolved descriptor and
//     records it verbatim.
//
// Telemetry:
//
//   - Both caches record spans through the OpenTelemetry API only, on
//     the global tracer provider. It records nothing until the program
//     sets one (the ocm CLI does so for transfer cv via
//     internal/telemetry.Setup).
//   - Each [BlobCache.Fetch] and [ReferenceCache.Resolve] starts a span
//     named [SpanBlobFetch] or [SpanReferenceResolve] with
//     [AttrCacheResult], [AttrOCIDigest] and [AttrOCIMediaType].
package cache
