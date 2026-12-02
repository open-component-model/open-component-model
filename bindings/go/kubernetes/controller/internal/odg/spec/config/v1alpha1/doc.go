// Package v1alpha1 defines the configuration type odg.config.ocm.software/v1alpha1 of
// the Open Delivery Gear service.
//
// It says which roles a process runs, where it listens, which database it uses, who may
// log in with which rights, where the scan policies of a tenant may read from and how
// long history is kept. Everything else the service needs is configured by the types of
// the subsystems it uses: scanners and the queue by scan.config.ocm.software, the
// proposed triage policy by triage.config.ocm.software, telemetry by
// telemetry.config.ocm.software, secrets by credentials.config.ocm.software (see
// ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/spec/identity/v1
// for the consumer identities the service resolves) and outbound connections by
// http.config.ocm.software.
//
// Besides the configuration the package holds what reads its tenants: Access, compiled
// once by CompileAccess, answers whether a tenant may read from a Location, which
// ParseLocation and LocationOfURL make from what a repository specification or an
// access names.
package v1alpha1
