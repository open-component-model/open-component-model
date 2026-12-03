// Package fetch fetches the content a scan target of kind reference names, for scanner
// drivers that are told where content is instead of being handed it.
//
// A [Fetcher] turns a reference into what a driver consumes anyway: an OCI reference by
// digest becomes an OCI image layout on disk with every platform of the artifact, a
// URL becomes an archive or a file. [Fetcher.Units] returns the units to run a tool on,
// as clitool.Units does for content, so that a driver needs no second code path.
//
// Everything that is fetched is named by a digest and checked against it while it is
// written: content with another digest fails the fetch with an error matching
// [ErrDigestMismatch], and nothing is scanned. Every error of a fetch matches
// scan.ErrFetch.
//
// The credential of a reference is a bearer token for that one fetch. It is sent to the
// host of the reference and to no other, kept in memory for the duration of the fetch,
// and appears in no error and no log of this package. It is not renewed: a fetch that
// outlasts it fails with an error matching [ErrCredentialExpired], and the scan is
// asked for again with a new reference.
//
// The package also holds the one implementation of the token protocol of OCI
// registries ([ParseChallenge], [RequestToken]): a fetch without credential uses it to
// read registries that hand out tokens to anybody, and a caller that makes references
// uses it to get the short-lived token a reference carries.
package fetch
