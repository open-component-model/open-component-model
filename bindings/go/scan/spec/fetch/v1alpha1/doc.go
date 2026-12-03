// Package v1alpha1 defines the settings of scanner services that fetch content
// themselves: the "fetch" section of a scanner configuration such as
// trivy.scanner.config.ocm.software/v1alpha1.
//
// It is no configuration type of its own. A scanner configuration embeds [Fetch] as a
// field and calls [Fetch.Validate] and [Merge] from its own Validate and Merge, so that
// every scanner service that fetches is configured and checked the same way.
package v1alpha1
