package scanpolicy

import (
	"cmp"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	openreportsv1alpha1 "github.com/openreports/reports-api/apis/openreports.io/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	odgv2 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/odg/v2"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/api/v1alpha1"
)

// What the controller writes as OpenReports objects.
//
// # Reports of a ScanPolicy
//
// Every resource the scan policy of a ScanPolicy selects has one Report or more in the
// namespace of the ScanPolicy, named <ScanPolicy>-<resource id>-<chunk> and owned by
// the ScanPolicy. Its scope is the Component or Resource object the ScanPolicy refers
// to, by name and UID; which resource of which component version it is about is in its
// annotations. So is what the controller keeps its books with: the digest of the
// report, the number of results it holds, the UID of its scope, and on chunk 0 the
// revision of the resource its reports were published for.
//
// Every open finding of the resource is one result:
//
//	source      the datasource of the finding: the scanner
//	policy      what was found: the CVE, the licence, the malware signature, the rule
//	            of a result of a SARIF log; else the key of the finding
//	rule        where: <package>@<version>, the file, the location of a result of a
//	            SARIF log (<file>:<line>); empty for other finding types
//	category    the finding type
//	severity    critical, high, medium, low or info, by the value of the effective
//	            categorisation (8 and above, 4, 2, 1, 0)
//	result      fail while the effective categorisation has a value above 0, skip when
//	            the finding was triaged down to 0
//	scored      true
//	message     the summary of the finding; for a result of a SARIF log what the tool
//	            said
//	timestamp   the day the finding was discovered
//	properties  id (of the finding), resultID (see identify), severity and
//	            effective_severity (the ids of the categorisations), due_date, digest,
//	            platforms, rescoring_id, justification (see justification),
//	            triage_policy, tenant
//
// What could not be found out is a result as well, with the result error: the last
// scan of a scanner that failed, a scan task that failed for good, and a resource
// whose content the tenant may not read. Its source is the scanner, or odg, its policy
// is "scan" and its message the reason.
//
// A scanner that scanned the resource and has nothing open for it is no result. It is
// counted in summary.pass of chunk 0. Beyond that, the summary of a report counts the
// results of that report: the counts of a resource are the sums over its reports.
//
// # The ClusterReport of the scanners
//
// The ClusterReport odg-scanners has one result per scanner of the service: pass while
// the scanner answers, fail with the reason while it does not. A scanner that only
// pushes its reports is never asked and has no health the service could tell: its
// result is skip, and says so (see scannerResults).
const (
	// reportSource names the controller as the producer of a report.
	reportSource = "odg"
	// scannersReport is the name of the ClusterReport about the scanners.
	scannersReport = "odg-scanners"

	// The labels of a report: the ScanPolicy it belongs to, the id of the resource in
	// the service, and the number of the chunk.
	labelPolicy     = "reports.delivery.ocm.software/policy"
	labelResourceID = "reports.delivery.ocm.software/resource-id"
	labelChunk      = "reports.delivery.ocm.software/chunk"
	// labelManagedBy marks every object the controller writes.
	labelManagedBy = "app.kubernetes.io/managed-by"
	managedBy      = "ocm-k8s-toolkit"

	// annotationDigest holds the digest of a report as it was written (see digest).
	annotationDigest = "reports.delivery.ocm.software/digest"
	// annotationResults holds the number of results of a report. It is what a
	// publication counts the results of a resource by whose reports it does not read.
	annotationResults = "reports.delivery.ocm.software/results"
	// annotationRevision marks chunk 0 of a resource with the revision of the resource
	// its reports were published for (see resourceChanged). A resource that has the
	// same revision now did not change, and its findings are not read.
	annotationRevision = "reports.delivery.ocm.software/revision"
	// annotationReports marks chunk 0 of a resource with the number of reports the
	// resource was published in. A resource that has another number of them in the
	// cluster lost one, and is published again (see resourceChanged).
	annotationReports = "reports.delivery.ocm.software/reports"
	// The annotations that say what a report is about.
	annotationComponent        = "reports.delivery.ocm.software/component"
	annotationComponentVersion = "reports.delivery.ocm.software/component-version"
	annotationResource         = "reports.delivery.ocm.software/resource"
	annotationResourceVersion  = "reports.delivery.ocm.software/resource-version"
	annotationResourceType     = "reports.delivery.ocm.software/resource-type"
	// annotationScope holds the UID of the object the report names as its scope (see
	// scopeOf). Reports that were written for an object of that name with another UID,
	// or before reports named one, are written anew (see resourceChanged).
	annotationScope = "reports.delivery.ocm.software/scope-uid"

	// propertyResultID is the property of a result that identifies it among all
	// results of all reports (see identify). The name is the one Policy Reporter reads
	// as the id of a result.
	propertyResultID = "resultID"

	// findingTypeSARIF is the type of the findings the service makes from the results
	// of a SARIF log (scan/sarif.DefaultFindingType).
	findingTypeSARIF = "finding/sarif"

	// policyScan is the policy of a result about a scan that did not work.
	policyScan = "scan"
	// categoryScan is its category.
	categoryScan = "scan"
	// policyScanner and categoryScanner are those of a result about a scanner.
	policyScanner   = "scanner"
	categoryScanner = "scanner"

	resultPass  = openreportsv1alpha1.Result("pass")
	resultFail  = openreportsv1alpha1.Result("fail")
	resultSkip  = openreportsv1alpha1.Result("skip")
	resultError = openreportsv1alpha1.Result("error")

	severityCritical = openreportsv1alpha1.ResultSeverity("critical")
	severityHigh     = openreportsv1alpha1.ResultSeverity("high")
	severityMedium   = openreportsv1alpha1.ResultSeverity("medium")
	severityLow      = openreportsv1alpha1.ResultSeverity("low")
	severityInfo     = openreportsv1alpha1.ResultSeverity("info")

	// A result is bounded in what it holds of a scanner's text, so that a report with
	// the most results it may have stays an object the cluster stores.
	maxResultMessage = 256
	maxResultName    = 128
)

// reportName is the name of the report with the given chunk of a resource: unique among
// the reports of all ScanPolicy objects of a namespace, because a resource id and a
// chunk are numbers and the last two parts of the name.
func reportName(policy string, resourceID int64, chunk int) string {
	return policy + "-" + strconv.FormatInt(resourceID, 10) + "-" + strconv.Itoa(chunk)
}

// severityOf maps the value of a categorisation to a severity of a result. The values
// of the built-in categorisations are 8, 4, 2, 1 and 0; a policy of its own may have
// others, which are read as the next lower one.
func severityOf(value int) openreportsv1alpha1.ResultSeverity {
	switch {
	case value >= 8:
		return severityCritical
	case value >= 4:
		return severityHigh
	case value >= 2:
		return severityMedium
	case value >= 1:
		return severityLow
	default:
		return severityInfo
	}
}

// findingData is what the mapping reads of the data of a finding, whatever its type.
type findingData struct {
	PackageName    string  `json:"package_name"`
	PackageVersion *string `json:"package_version"`
	CVE            string  `json:"cve"`
	Summary        *string `json:"summary"`
	License        *struct {
		Name string `json:"name"`
	} `json:"license"`
	Finding *struct {
		Filename string `json:"filename"`
		Malware  string `json:"malware"`
	} `json:"finding"`
}

// sarifData is what the mapping reads of the data of a finding that was made from a
// result of a SARIF log (scan/sarif.Report writes it).
type sarifData struct {
	RuleID    string `json:"rule_id"`
	Message   string `json:"message"`
	Locations []struct {
		URI       string `json:"uri"`
		StartLine int    `json:"start_line"`
		Logical   string `json:"logical"`
	} `json:"locations"`
}

// sarifSubject returns the policy, the rule and the message of the result for a finding
// of the type findingTypeSARIF: the id of the rule that was broken, the first location
// the tool gave ("<file>:<line>", the file alone, or the name of a logical location),
// and what the tool said. A finding that names no rule is named by its key, one without
// a location has no rule, and one without a message says what it is. It reports false
// for data that is not of that shape.
func sarifSubject(finding *odgv2.Finding) (policy, rule, message string, ok bool) {
	var data sarifData
	if err := json.Unmarshal(finding.Data, &data); err != nil {
		return "", "", "", false
	}
	for _, location := range data.Locations {
		if location.URI != "" {
			rule = location.URI
			if location.StartLine > 0 {
				rule += ":" + strconv.Itoa(location.StartLine)
			}
			break
		}
		if location.Logical != "" {
			rule = location.Logical
			break
		}
	}
	policy = cmp.Or(data.RuleID, finding.Key)
	message = data.Message
	if message == "" {
		message = strings.TrimPrefix(finding.Type, "finding/") + " " + finding.Key
	}
	return policy, rule, message, true
}

// subject returns the policy, the rule and the message of the result for a finding.
func subject(finding *odgv2.Finding) (policy, rule, message string) {
	if finding.Type == findingTypeSARIF {
		if policy, rule, message, ok := sarifSubject(finding); ok {
			return policy, rule, message
		}
	}
	var data findingData
	// Data that is not shaped as the mapping expects is the data of a type it does not
	// know: such a finding is named by its key.
	if err := json.Unmarshal(finding.Data, &data); err != nil {
		data = findingData{}
	}
	pkg := data.PackageName
	if pkg != "" && data.PackageVersion != nil && *data.PackageVersion != "" {
		pkg += "@" + *data.PackageVersion
	}
	switch {
	case data.CVE != "":
		policy, rule = data.CVE, pkg
		message = policy
		if rule != "" {
			message += " in " + rule
		}
	case data.License != nil && data.License.Name != "":
		policy, rule = data.License.Name, pkg
		message = "licence " + policy
		if rule != "" {
			message = rule + " has the licence " + policy
		}
	case data.Finding != nil && data.Finding.Malware != "":
		policy, rule = data.Finding.Malware, data.Finding.Filename
		message = policy
		if rule != "" {
			message += " in " + rule
		}
	default:
		policy = finding.Key
		message = strings.TrimPrefix(finding.Type, "finding/") + " " + finding.Key
	}
	if data.Summary != nil && *data.Summary != "" {
		message = *data.Summary
	}
	return policy, rule, message
}

// justification returns why the finding does not affect the resource: the justification
// of the rescoring that decides its effective severity (odgv2.Finding.Justification),
// "" when that gives none or nothing decides. A result has it as the property
// "justification", and has no such property without one.
func justification(finding *odgv2.Finding) string {
	return string(finding.Justification)
}

// findingResult maps an open finding of a resource to a result.
func findingResult(finding *odgv2.Finding) openreportsv1alpha1.ReportResult {
	policy, rule, message := subject(finding)
	outcome := resultFail
	if finding.EffectiveSeverityValue <= 0 {
		outcome = resultSkip
	}
	properties := map[string]string{
		propertyID:           strconv.FormatInt(finding.ID, 10),
		"severity":           finding.Severity,
		"effective_severity": finding.EffectiveSeverity,
		"triage_policy":      finding.TriagePolicy,
		"tenant":             finding.Resource.Tenant,
	}
	if finding.DueDate != nil {
		properties["due_date"] = finding.DueDate.Format(time.DateOnly)
	}
	if finding.Resource.Digest != "" {
		properties["digest"] = finding.Resource.Digest
	}
	if len(finding.Platforms) > 0 {
		properties["platforms"] = strings.Join(finding.Platforms, ",")
	}
	if finding.RescoringID != nil && *finding.RescoringID != "" {
		properties["rescoring_id"] = *finding.RescoringID
	}
	if reason := justification(finding); reason != "" {
		properties["justification"] = reason
	}
	return openreportsv1alpha1.ReportResult{
		Source:      finding.Datasource,
		Policy:      shorten(policy, maxResultName),
		Rule:        shorten(rule, maxResultName),
		Category:    finding.Type,
		Severity:    severityOf(finding.EffectiveSeverityValue),
		Timestamp:   metav1.Timestamp{Seconds: finding.DiscoveredAt.Unix()},
		Result:      outcome,
		Scored:      true,
		Description: shorten(message, maxResultMessage),
		Properties:  properties,
	}
}

// scanStateID is the id of a result about the scan state of a resource: of what the
// scanner with the given name could not find out, or of what could not be found out
// about the resource before any scanner (the empty name).
func scanStateID(scanner string) string {
	return "scan:" + scanner
}

// scanStateResults returns the results for what could not be found out about a
// resource: one per scanner whose last scan failed or whose task failed for good, and
// one for the resource itself when it is not linked to its artifact or its digest could
// not be found out.
func scanStateResults(report *odgv2.ResourceReport) []openreportsv1alpha1.ReportResult {
	resource := &report.Resource
	failure := func(scanner, reason string, at time.Time) openreportsv1alpha1.ReportResult {
		properties := map[string]string{propertyID: scanStateID(scanner), "tenant": report.Tenant}
		if resource.Resource.Digest != "" {
			properties["digest"] = resource.Resource.Digest
		}
		source := scanner
		if source == "" {
			source = reportSource
		}
		return openreportsv1alpha1.ReportResult{
			Source:      source,
			Policy:      policyScan,
			Category:    categoryScan,
			Severity:    severityHigh,
			Timestamp:   metav1.Timestamp{Seconds: at.Unix()},
			Result:      resultError,
			Scored:      true,
			Description: shorten(reason, maxResultMessage),
			Properties:  properties,
		}
	}

	// The reasons the failed tasks give, by scanner; the task that finds out the digest
	// of a resource has no scanner.
	type failed struct {
		reason string
		at     time.Time
	}
	tasks := map[string]failed{}
	for _, task := range report.Tasks {
		if task.State != odgv2.TaskStateFailed || task.Kind == odgv2.TaskKindWriteback {
			continue
		}
		tasks[task.Scanner] = failed{reason: task.LastError, at: task.NotBefore}
	}

	var results []openreportsv1alpha1.ReportResult
	if resource.LinkError != "" {
		results = append(results, failure("", resource.LinkError, resource.LastSeenAt))
		// What a task says about a resource that may not be read adds nothing.
		delete(tasks, "")
	}
	for _, scan := range resource.LastScans {
		if scan.Status != odgv2.ScanStatusFailed {
			continue
		}
		reason := fmt.Sprintf("the last scan by %s failed", scan.Scanner)
		if task, ok := tasks[scan.Scanner]; ok && task.reason != "" {
			reason = task.reason
		}
		delete(tasks, scan.Scanner)
		results = append(results, failure(scan.Scanner, reason, scan.FinishedAt))
	}
	for _, scanner := range slices.Sorted(maps.Keys(tasks)) {
		task := tasks[scanner]
		reason := task.reason
		if reason == "" {
			reason = "the scan task failed"
			if scanner == "" {
				reason = "the digest of the resource could not be found out"
			}
		}
		results = append(results, failure(scanner, reason, task.at))
	}
	return results
}

// passed counts the scanners that scanned the resource and have nothing open for it:
// their last scan succeeded and none of the results of the resource that fail is
// theirs.
func passed(report *odgv2.ResourceReport, results []openreportsv1alpha1.ReportResult) int {
	failing := map[string]struct{}{}
	for i := range results {
		if results[i].Result != resultSkip {
			failing[results[i].Source] = struct{}{}
		}
	}
	count := 0
	for _, scan := range report.Resource.LastScans {
		if _, fails := failing[scan.Scanner]; !fails && scan.Status == odgv2.ScanStatusSucceeded {
			count++
		}
	}
	return count
}

// reportFrame returns the report with the given chunk of a resource of a ScanPolicy
// that holds the given number of results, without them: everything a chunk says that
// does not depend on which results it holds, except what chunk 0 counts as passed.
// scope is the UID of the object the ScanPolicy refers to (see scopeOf).
func reportFrame(
	policy *v1alpha1.ScanPolicy, report *odgv2.ResourceReport, scope types.UID, chunk, results, limit int,
) *openreportsv1alpha1.Report {
	resource := &report.Resource.Resource
	annotations := map[string]string{
		annotationComponent:    resource.ComponentName,
		annotationResource:     resource.Name,
		annotationResourceType: resource.Type,
		annotationResults:      strconv.Itoa(results),
	}
	if resource.ComponentVersion != "" {
		annotations[annotationComponentVersion] = resource.ComponentVersion
	}
	if resource.Version != "" {
		annotations[annotationResourceVersion] = resource.Version
	}
	if scope != "" {
		annotations[annotationScope] = string(scope)
	}
	return &openreportsv1alpha1.Report{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: policy.GetNamespace(),
			Name:      reportName(policy.GetName(), report.ResourceID, chunk),
			Labels: map[string]string{
				labelManagedBy:  managedBy,
				labelPolicy:     policy.GetName(),
				labelResourceID: strconv.FormatInt(report.ResourceID, 10),
				labelChunk:      strconv.Itoa(chunk),
			},
			Annotations: annotations,
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion:         v1alpha1.GroupVersion.String(),
				Kind:               v1alpha1.KindScanPolicy,
				Name:               policy.GetName(),
				UID:                policy.GetUID(),
				Controller:         new(true),
				BlockOwnerDeletion: new(true),
			}},
		},
		Source:        reportSource,
		Scope:         scopeOf(policy, scope),
		Configuration: &openreportsv1alpha1.ReportConfiguration{Limits: openreportsv1alpha1.Limits{MaxResults: limit}},
	}
}

// scopeOf is the object the reports of a ScanPolicy are about: the Component or the
// Resource it refers to, with the UID that object has in the cluster, so that the scope
// is a reference to that object and to no other of its name. The resource version is
// left out: the reports are about what the object names, not about a state of it.
func scopeOf(policy *v1alpha1.ScanPolicy, uid types.UID) *corev1.ObjectReference {
	scope := &corev1.ObjectReference{APIVersion: v1alpha1.GroupVersion.String(), Namespace: policy.GetNamespace(), UID: uid}
	switch {
	case policy.Spec.ComponentRef != nil:
		scope.Kind, scope.Name = v1alpha1.KindComponent, policy.Spec.ComponentRef.Name
	case policy.Spec.ResourceRef != nil:
		scope.Kind, scope.Name = v1alpha1.KindResource, policy.Spec.ResourceRef.Name
	default:
		return nil
	}
	return scope
}

// identify gives every result of a resource of a ScanPolicy the property resultID: what
// the result goes by among all results of all reports of the cluster. It is made from
// the namespace and the name of the ScanPolicy, which stand for the tenant and the scan
// policy, the id of the resource and the id of the result (propertyID: the id of the
// finding, or what names a scan state), and from nothing a result says: a result keeps
// it while its severity, its outcome and its message change. The id of a finding alone
// would not do: the tenants share the findings of an artifact they both use, and so do
// two resources of one tenant that are the same artifact.
//
// Readers of reports that keep results by an id of their own making need it. Policy
// Reporter derives one from the scope, the policy, the rule, the outcome, the category
// and the message of a result, which is the same for two scanners that report one
// vulnerability in one package, and for the same finding in two namespaces; it uses
// this property instead when a result has it. The id is 32 hex digits, the first half
// of a SHA-256.
func identify(policy *v1alpha1.ScanPolicy, resourceID int64, results []openreportsv1alpha1.ReportResult) {
	for i := range results {
		h := newHasher()
		h.text("result id", policy.GetNamespace(), policy.GetName(), results[i].Properties[propertyID])
		h.number(resourceID)
		sum := h.digest()
		results[i].Properties[propertyResultID] = hex.EncodeToString(sum[:16])
	}
}

// scannerResults returns the results of the ClusterReport about the scanners, one per
// scanner, sorted by its name. A result says since when it holds: the time of the
// result that said the same before, in previous, and now for one that says something
// new. So the report only changes when a scanner does.
//
// A scanner that only pushes its reports (odgv2.Scanner.PushOnly) is listed by the
// service as healthy, for clients that would raise an alarm otherwise, and is never
// asked: nothing is known of whether it works. Its result is skip, not pass, with the
// property push_only. It is not left out: its findings name it as their source in the
// reports of the resources, and whoever looks a source up here is to find it.
func scannerResults(scanners []odgv2.Scanner, previous []openreportsv1alpha1.ReportResult, now time.Time) []openreportsv1alpha1.ReportResult {
	before := make(map[string]*openreportsv1alpha1.ReportResult, len(previous))
	for i := range previous {
		before[previous[i].Rule] = &previous[i]
	}
	results := make([]openreportsv1alpha1.ReportResult, 0, len(scanners))
	for i := range scanners {
		scanner := &scanners[i]
		result := openreportsv1alpha1.ReportResult{
			Source:     reportSource,
			Policy:     policyScanner,
			Rule:       scanner.Name,
			Category:   categoryScanner,
			Result:     resultPass,
			Scored:     true,
			Timestamp:  metav1.Timestamp{Seconds: now.Unix()},
			Properties: map[string]string{},
		}
		if scanner.Version != "" {
			result.Properties["version"] = scanner.Version
		}
		if scanner.DBUpdatedAt != nil {
			result.Properties["db_updated_at"] = scanner.DBUpdatedAt.UTC().Format(time.RFC3339)
		}
		if len(scanner.FindingTypes) > 0 {
			result.Properties["finding_types"] = strings.Join(scanner.FindingTypes, ",")
		}
		switch {
		case scanner.PushOnly:
			result.Result, result.Scored = resultSkip, false
			result.Properties["push_only"] = "true"
			result.Description = "the scanner pushes its reports: the service never asks it, and tells nothing about its health"
		case scanner.Healthy:
			result.Description = "the scanner answers the service"
		default:
			result.Result, result.Severity = resultFail, severityHigh
			result.Description = shorten(cmp.Or(scanner.LastError, "the scanner has not answered the service"), maxResultMessage)
		}
		if old, ok := before[scanner.Name]; ok {
			same := result
			same.Timestamp = old.Timestamp
			if resultDigest(&same) == resultDigest(old) {
				result = same
			}
		}
		results = append(results, result)
	}
	slices.SortFunc(results, func(a, b openreportsv1alpha1.ReportResult) int { return strings.Compare(a.Rule, b.Rule) })
	return results
}

// shorten cuts text to at most limit bytes, at a character boundary.
func shorten(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	return prefix(text, limit-len(ellipsis)) + ellipsis
}
