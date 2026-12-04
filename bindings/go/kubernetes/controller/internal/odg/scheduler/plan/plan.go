// Package plan holds what the scheduler and the dispatcher both read from a scan policy:
// the stored spec with its defaults applied, and which tasks of the work queue the usage
// of an artifact needs under it.
//
// The scheduler plans the tasks of every resource a policy selects when it expands the
// policy; the dispatcher plans them for a resource whose digest it has just found out.
// Both ask here, so that "this artifact needs a content scan" is decided in one place.
package plan

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"time"

	odgv2 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/odg/v2"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/scanners"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/triage"
)

// The priorities tasks are planned with. A task a client triggers has the highest
// priority; that is the decision of the API.
const (
	// PriorityContent is the priority of the first scan of an artifact by a scanner.
	PriorityContent = store.PriorityHigh
	// PriorityResolve is the priority of finding out the digest of a resource.
	PriorityResolve = store.PriorityMedium
	// PriorityChange is the priority of reading an artifact again that its source
	// announced a change for.
	PriorityChange = store.PriorityMedium
	// PriorityResync is the priority of reading an artifact again because an interval
	// has passed.
	PriorityResync = store.PriorityLow
)

// DefaultRetryInterval is how long an artifact a scanner has never scanned successfully
// waits after a scan of it was skipped or failed, before a content scan is asked for
// again, when neither the policy nor the scanner names an interval for scanning again.
const DefaultRetryInterval = 24 * time.Hour

// Spec is the spec of a scan policy as the service works with it: what the API stored,
// with every default applied and every duration parsed.
type Spec struct {
	// Repository is the OCM repository specification the component is resolved from.
	Repository []byte
	// Component is the name of the component.
	Component string
	// Versions and Resources select what the policy covers.
	Versions  odgv2.VersionSelector
	Resources odgv2.ResourceSelector
	// Recursive says that the component versions referenced by a covered version,
	// transitively, are covered as well.
	Recursive bool
	// Scanners are the scanners to scan with; empty leaves the choice to the service.
	Scanners []string
	// Mode is what a content scan is given.
	Mode scan.Mode
	// Interval is how often the policy is expanded (`interval` of the spec); zero leaves
	// it to the configuration of the service. It says nothing about scans.
	Interval time.Duration
	// RescanInterval is how often an artifact is read again whatever was announced
	// (`rescan_interval` of the spec); zero leaves it to the resync interval of each
	// scanner.
	RescanInterval time.Duration
	// Suspended says that the policy is kept but not expanded.
	Suspended bool
}

// Decode reads the stored spec of a scan policy. It fails for a spec the service cannot
// work with; the error says which member is the reason.
func Decode(raw []byte) (Spec, error) {
	var api odgv2.ScanPolicySpec
	if err := json.Unmarshal(raw, &api); err != nil {
		return Spec{}, fmt.Errorf("invalid scan policy spec: %w", err)
	}
	spec := Spec{
		Repository: api.Repository,
		Component:  api.Component,
		Versions:   api.Versions,
		Resources:  api.Resources,
		Recursive:  api.Recursive == nil || *api.Recursive,
		Scanners:   api.Scanners,
		Suspended:  api.Suspend != nil && *api.Suspend,
	}
	var errs []error
	if spec.Component == "" {
		errs = append(errs, errors.New("component is empty"))
	}
	if len(spec.Repository) == 0 {
		errs = append(errs, errors.New("repository is empty"))
	}
	if latest := spec.Versions.Latest; latest != nil && *latest < 1 {
		errs = append(errs, fmt.Errorf("versions.latest is %d, must be at least 1", *latest))
	}
	var err error
	if spec.Mode, err = scan.ParseMode(string(api.Mode)); err != nil {
		errs = append(errs, fmt.Errorf("mode: %w", err))
	}
	if spec.Interval, err = duration(api.Interval); err != nil {
		errs = append(errs, fmt.Errorf("interval: %w", err))
	}
	if spec.RescanInterval, err = duration(api.RescanInterval); err != nil {
		errs = append(errs, fmt.Errorf("rescan_interval: %w", err))
	}
	if err := errors.Join(errs...); err != nil {
		return Spec{}, fmt.Errorf("invalid scan policy spec: %w", err)
	}
	return spec, nil
}

// duration parses a duration of the API; an absent one is zero.
func duration(text odgv2.Duration) (time.Duration, error) {
	if text == "" {
		return 0, nil
	}
	return ParseDuration(text)
}

// durationForm is the Duration of the contract.
var durationForm = regexp.MustCompile(`^([0-9]+(\.[0-9]+)?(ns|us|µs|ms|s|m|h))+$`)

// ParseDuration reads a duration of the contract: exactly the strings the Duration
// pattern of the contract matches and whose value time.ParseDuration can hold. That is
// narrower than what time.ParseDuration reads: a sign, a zero without unit and a number
// without a digit on either side of its point are refused. It is the one reading of a
// duration of a scan policy: the service checks a spec that is put with it, and the
// scheduler and the dispatcher read a stored spec with it.
func ParseDuration(value string) (time.Duration, error) {
	if !durationForm.MatchString(value) {
		return 0, fmt.Errorf("%q is not a duration: decimal numbers, each followed by a unit (ns, us, ms, s, m, h), "+
			"such as 90m, 24h or 1h30m", value)
	}
	duration, err := time.ParseDuration(value)
	if err != nil {
		return 0, fmt.Errorf("%q is not a duration the service can hold", value)
	}
	return duration, nil
}

// Scanners is what planning needs to know about the scanners of the service;
// *scanners.Registry is the implementation.
type Scanners interface {
	// Select returns the scanners that scan a resource (see scanners.Registry.Select).
	Select(res scan.Resource, policy triage.Policy, requested []string) ([]string, error)
	// Get returns the settings of a scanner.
	Get(name string) (scanners.Scanner, bool)
	// Status returns what the scanner last reported about itself; its version is read
	// from it.
	Status(name string) (scanners.Status, bool)
}

// ArtifactTasks returns the tasks the artifact of a resource needs under a scan policy,
// ordered by scanner:
//
//   - a content task for every scanner that scans the resource and has never scanned
//     the artifact successfully (store.ArtifactScan.SucceededAt), with the mode of the
//     policy and the given cause. When the scanner has no scan of the artifact at all,
//     it is asked for at once. When its last scan was skipped (the scanner does not
//     scan such an artifact, there was nothing to give it) or failed, it is asked for
//     again only once the interval for scanning again has passed since that scan
//     finished: the rescan interval of the policy, or the resync interval of the
//     scanner, or DefaultRetryInterval. It is asked for sooner when the scanner whose
//     SBOMs it reads (sbomFrom) has scanned the artifact successfully since: what it
//     was skipped for want of is there now; and when the scanner reports another
//     version than the one that skipped or failed (store.ArtifactScan.ScannerVersion,
//     both known): another version may come to another result. Asking again is what
//     brings a failed task of the scanner back, in the mode the policy has now; until
//     then it stays failed, and a skipped scan stays the last word. (A task that is
//     still being retried is in the queue, and needs nobody to ask for it.)
//   - a match task with the cause "resync" for every scanner whose last success is
//     longer ago than the interval of the policy or, without one, the resync interval
//     of the scanner. Without either interval the scanner is only asked again when it
//     says something changed.
//
// A scanner that has scanned the artifact successfully is never planned a content task
// here. Its content is scanned again when a client asks for that
// (service.TriggerInput.Content), and when a match task finds nothing to match: no
// stored SBOM, or an inventory without components that the scanner, in the version it
// declares, has not been asked about the content for (the dispatcher decides that
// when it has the task, with what is stored then; see package dispatch).
//
// states is the scan state of the artifact with every scanner (store.ArtifactScans),
// now the time the intervals are measured against. The error is that of the selection:
// the policy names a scanner the service does not have.
func ArtifactTasks(
	reg Scanners, policy triage.Policy, spec Spec, res scan.Resource, artifactID int64, states []store.ArtifactScan,
	now time.Time, contentCause string,
) ([]store.NewTask, error) {
	selected, err := reg.Select(res, policy, spec.Scanners)
	if err != nil {
		return nil, err
	}
	selected = slices.Clone(selected)
	slices.Sort(selected)

	stateOf := func(scanner string) *store.ArtifactScan {
		for i := range states {
			if states[i].ArtifactID == artifactID && states[i].Scanner == scanner {
				return &states[i]
			}
		}
		return nil
	}
	var tasks []store.NewTask
	for _, name := range selected {
		state := stateOf(name)
		settings, _ := reg.Get(name)
		interval := spec.RescanInterval
		if interval == 0 {
			interval = settings.ResyncInterval
		}
		if state == nil || state.SucceededAt == nil {
			if state != nil && state.Status != store.ScanSucceeded {
				retry := interval
				if retry <= 0 {
					retry = DefaultRetryInterval
				}
				source := stateOf(settings.SBOMFrom)
				supplied := settings.SBOMFrom != "" && source != nil && source.SucceededAt != nil && source.SucceededAt.After(state.FinishedAt)
				status, _ := reg.Status(name)
				reported := status.Capabilities.Version
				upgraded := reported != "" && state.ScannerVersion != "" && reported != state.ScannerVersion
				if state.FinishedAt.Add(retry).After(now) && !supplied && !upgraded {
					continue
				}
			}
			tasks = append(tasks, store.NewTask{
				Kind: store.TaskContent, Scanner: name, ArtifactID: artifactID, Mode: spec.Mode, ModeOfPolicy: true,
				Priority: PriorityContent, Cause: contentCause,
			})
			continue
		}
		succeededAt := state.SucceededAt
		if interval > 0 && !succeededAt.Add(interval).After(now) {
			tasks = append(tasks, store.NewTask{
				Kind: store.TaskMatch, Scanner: name, ArtifactID: artifactID,
				Priority: PriorityResync, Cause: store.CauseResync,
			})
		}
	}
	return tasks, nil
}
