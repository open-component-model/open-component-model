// Package v1alpha1 defines the listener settings every scanner service shares: the
// "server" section of a scanner configuration such as
// trivy.scanner.config.ocm.software/v1alpha1.
//
// It is no configuration type of its own. A scanner configuration embeds [Server] as a
// field and calls [Server.Validate], [Merge] and [WithDefaults] from its own Validate,
// Merge and LookupConfig, so that every scanner service is configured, checked and
// defaulted the same way.
package v1alpha1
