package odg_test

// The harness of the tests that have the service scan: a scanner service that answers
// what a test tells it to, a registry that counts what is asked of it, component
// versions to publish there, the service with the scheduler and the dispatcher of the
// binary on short waits, and what a test reads back.

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/specs-go"
	ociImageSpecV1 "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/oras-project/oras-go/v3/content"
	"github.com/oras-project/oras-go/v3/registry/remote"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/registry"

	"ocm.software/open-component-model/bindings/go/blob/inmemory"
	genericv1 "ocm.software/open-component-model/bindings/go/configuration/generic/v1/spec"
	descriptor "ocm.software/open-component-model/bindings/go/descriptor/runtime"
	v2 "ocm.software/open-component-model/bindings/go/descriptor/v2"
	odgv2 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/odg/v2"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/cmd/odg/app"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/ocmplugins"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/dispatch"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/ocmaccess"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/scheduler"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/server"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store/storetest"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/telemetry"
	ociaccessv1 "ocm.software/open-component-model/bindings/go/oci/spec/access/v1"
	"ocm.software/open-component-model/bindings/go/repository"
	ocmruntime "ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/scan"
	scanservice "ocm.software/open-component-model/bindings/go/scan/service"
)

// The waits of the scheduler and the dispatcher in tests: the code of the binary, asked
// to look for work more often than a production process does.
var (
	rtQuickScheduler = scheduler.Options{
		ExpansionPoll:       50 * time.Millisecond,
		ExpansionBackoff:    50 * time.Millisecond,
		RematchInterval:     100 * time.Millisecond,
		WaveRecovery:        time.Hour,
		ChangeFeedInterval:  100 * time.Millisecond,
		SummaryInterval:     50 * time.Millisecond,
		SummaryDebounce:     -1,
		MaintenanceInterval: 100 * time.Millisecond,
		OperationsPoll:      50 * time.Millisecond,
		MetricsTTL:          10 * time.Millisecond,
	}
	rtQuickDispatcher = dispatch.Options{
		IdleMin:        20 * time.Millisecond,
		IdleMax:        40 * time.Millisecond,
		BusyDelay:      100 * time.Millisecond,
		RateLimitDelay: 50 * time.Millisecond,
		SBOMWait:       100 * time.Millisecond,
		RetryBackoff:   5 * time.Millisecond,
		PollDelay:      50 * time.Millisecond,
		MetricsTTL:     10 * time.Millisecond,
	}
)

// rtComponents returns the parts of the odg binary, with its scheduler and its dispatcher
// built with the given options.
func rtComponents(s scheduler.Options, d dispatch.Options) []server.Registration {
	registered := app.Components()
	for i := range registered {
		switch registered[i].Name {
		case "scheduler":
			registered[i].New = scheduler.NewWith(s)
		case "dispatcher":
			registered[i].New = dispatch.NewWith(d)
		}
	}
	return registered
}

// rtScannerEntry is one scanner of a scan.config.ocm.software.
func rtScannerEntry(name, endpoint string, more entry) entry {
	scanner := entry{"name": name, "endpoint": endpoint, "concurrency": 4, "timeout": "30s"}
	for key, value := range more {
		scanner[key] = value
	}
	return scanner
}

// rtScanEntry is the scan.config.ocm.software of a test process: the given scanners, and
// policies that are expanded once and then only when a test makes them due.
func rtScanEntry(more entry, scanners ...entry) entry {
	config := entry{
		"type":               "scan.config.ocm.software/v1alpha1",
		"scanners":           scanners,
		"resolveInterval":    "1h",
		"resolveConcurrency": 2,
		"leaseDuration":      "30s",
		"maxAttempts":        3,
	}
	for key, value := range more {
		config[key] = value
	}
	return config
}

// rtPlainHTTPEntry lets a process reach hosts without TLS.
func rtPlainHTTPEntry(hosts ...string) entry {
	settings := entry{}
	for _, host := range hosts {
		settings[host] = entry{"plainHTTP": true}
	}
	return entry{"type": "http.config.ocm.software/v1alpha1", "hosts": settings}
}

// rtStartScanning runs a service with the given roles and waits until it is ready.
func rtStartScanning(t *testing.T, db *storetest.DB, s scheduler.Options, d dispatch.Options, roles []string, entries ...entry) *service {
	t.Helper()
	return rtStartScanningFor(t, db, s, d, roles, nil, entries...)
}

// rtStartScanningFor runs a service whose configuration restricts tenants to
// repositories (the tenants of its odg.config.ocm.software), and waits until it is ready.
func rtStartScanningFor(t *testing.T, db *storetest.DB, s scheduler.Options, d dispatch.Options, roles []string, tenants []entry, entries ...entry) *service {
	t.Helper()
	all := serviceEntries(t, db.Config, roles...)
	if tenants != nil {
		for _, configured := range all {
			if configured["type"] == "odg.config.ocm.software/v1alpha1" {
				configured["tenants"] = tenants
			}
		}
	}
	started := startService(t, rtComponents(s, d), configFile(t, append(all, entries...)...))
	started.waitReady()
	return started
}

// rtTenantEntry is one entry of the tenants of an odg.config.ocm.software: the tenants a
// pattern matches may read the given repositories, and nothing else.
func rtTenantEntry(pattern string, repositories ...string) entry {
	if repositories == nil {
		repositories = []string{}
	}
	return entry{"pattern": pattern, "repositories": repositories}
}

// rtMetric returns the value of a rtMetric of the service with the given labels, as it is
// scraped.
func (s *service) rtMetric(name string, labels ...string) (float64, bool) {
	s.t.Helper()
	status, body, _ := s.get(server.PathMetrics)
	require.Equal(s.t, http.StatusOK, status)
	return rtScraped(body, name, labels...)
}

// rtScraped finds a sample in a scrape: the one of the metric that has every given label
// (pairs of name and value).
func rtScraped(body, name string, labels ...string) (float64, bool) {
	for line := range strings.Lines(body) {
		line = strings.TrimSpace(line)
		rest, ok := strings.CutPrefix(line, name)
		if !ok || (!strings.HasPrefix(rest, "{") && !strings.HasPrefix(rest, " ")) {
			continue
		}
		matches := true
		for i := 0; i+1 < len(labels); i += 2 {
			matches = matches && strings.Contains(rest, labels[i]+`="`+labels[i+1]+`"`)
		}
		if !matches {
			continue
		}
		value, err := strconv.ParseFloat(rest[strings.LastIndex(rest, " ")+1:], 64)
		if err == nil {
			return value, true
		}
	}
	return 0, false
}

// rtStub is a scanner that answers what a test tells it to and remembers what it was
// asked. It is served through the handler of the scanner contract.
type rtStub struct {
	mu sync.Mutex
	// capabilities is what the scanner declares.
	capabilities scan.Capabilities
	// platforms are the platforms the content of an image is reported for; empty
	// reports content as one result without platform.
	platforms []string
	// findings returns the vulnerabilities to report for a platform of a request.
	findings func(req scan.Request, platform string) []scan.VulnerabilityFinding
	// other returns the findings of other types to report for a platform of a request.
	other func(req scan.Request, platform string) []scan.Finding
	// refuse, when it returns an error, is the answer to a request; n counts the
	// requests from 1.
	refuse func(req scan.Request, n int) error
	// inventory says whether content scans return an SBOM per result.
	inventory bool
	// sbom, when set, returns the inventory a content scan takes of a platform of a
	// request, in place of rtInventoryOf.
	sbom     func(req scan.Request, platform string) []byte
	requests []scan.Request
	// URL is where the scanner is served.
	URL string
}

var _ scan.Scanner = (*rtStub)(nil)

// change changes what the scanner declares or answers, while it is served.
func (s *rtStub) change(apply func(s *rtStub)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	apply(s)
}

// refresh gives the scanner a newer vulnerability database.
func (s *rtStub) refresh(at time.Time) {
	s.change(func(s *rtStub) { s.capabilities.DBUpdatedAt = at })
}

func (s *rtStub) Capabilities(context.Context) (scan.Capabilities, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.capabilities, nil
}

func (s *rtStub) Scan(_ context.Context, req scan.Request) (*scan.Report, error) {
	// The content is gone when the request is answered: what a test looks at later is
	// the request without it.
	seen := scan.Request{Resource: req.Resource, Target: scan.Target{Kind: req.Target.Kind}}
	for _, part := range req.Target.Parts {
		seen.Target.Parts = append(seen.Target.Parts, scan.Part{Platform: part.Platform, MediaType: part.MediaType})
	}
	// What the test set is read under the lock; the answer is made without it, so that
	// a refusal that waits does not keep the scanner from saying what it can do.
	s.mu.Lock()
	s.requests = append(s.requests, seen)
	n := len(s.requests)
	capabilities, layout, findings, other, refuse, inventory, sbom := s.capabilities, s.platforms, s.findings, s.other, s.refuse, s.inventory, s.sbom
	s.mu.Unlock()
	if refuse != nil {
		if err := refuse(req, n); err != nil {
			return nil, err
		}
	}

	now := time.Now().UTC()
	report := &scan.Report{
		Target:         req.Target.Kind,
		ScannerVersion: capabilities.Version,
		DBUpdatedAt:    capabilities.DBUpdatedAt,
		StartedAt:      now,
		FinishedAt:     now,
	}
	platforms := []string{""}
	switch {
	case req.Target.Kind == scan.TargetKindSBOM:
		platforms = platforms[:0]
		for _, part := range req.Target.Parts {
			platforms = append(platforms, part.Platform)
		}
	case req.Target.Kind == scan.TargetKindOCILayout && len(layout) > 0:
		platforms = layout
	}
	for _, platform := range platforms {
		result := scan.PlatformResult{Platform: platform}
		if findings != nil {
			result.Vulnerabilities = findings(req, platform)
		}
		if other != nil {
			result.Other = other(req, platform)
		}
		if inventory && req.Target.Kind != scan.TargetKindSBOM {
			document := rtInventoryOf(req.Resource, platform)
			if sbom != nil {
				document = sbom(req, platform)
			}
			result.SBOM = &scan.SBOM{Format: scan.SBOMFormatCycloneDX, Document: document}
		}
		report.Results = append(report.Results, result)
	}
	return report, nil
}

// seen returns the requests the scanner was asked so far.
func (s *rtStub) seen() []scan.Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.requests)
}

// scansOf returns how often the scanner was asked about the artifact with a digest.
func (s *rtStub) scansOf(digest string) int {
	n := 0
	for _, request := range s.seen() {
		if request.Resource.Digest == digest {
			n++
		}
	}
	return n
}

// rtInventoryOf is the SBOM the stub takes of a resource: a CycloneDX document with two
// packages, one under a permissive and one under a copyleft licence.
func rtInventoryOf(res scan.Resource, platform string) []byte {
	return fmt.Appendf(nil, `{"bomFormat":"CycloneDX","specVersion":"1.6","metadata":{"component":{"type":"container","name":%q,"version":%q}},`+
		`"components":[`+
		`{"type":"library","bom-ref":"pkg:apk/alpine/openssl@1.1.1","name":"openssl","version":"1.1.1","purl":"pkg:apk/alpine/openssl@1.1.1","licenses":[{"license":{"id":"MIT"}}]},`+
		`{"type":"library","bom-ref":"pkg:apk/alpine/readline@8.2","name":"readline","version":"8.2","purl":"pkg:apk/alpine/readline@8.2","licenses":[{"license":{"id":"GPL-3.0-only"}}]}`+
		`]}`, res.Name+" "+platform, res.Version)
}

// rtNewStub serves a scanner with the given name that scans everything, reports
// vulnerabilities and takes an inventory of content.
func rtNewStub(t *testing.T, name string) *rtStub {
	t.Helper()
	s := &rtStub{
		capabilities: scan.Capabilities{
			Name:         name,
			Version:      "1.0.0",
			FindingTypes: []scan.FindingType{scan.FindingTypeVulnerability},
		},
		inventory: true,
	}
	s.URL = rtServeScanner(t, s)
	return s
}

// rtServeScanner serves a scanner through the handler of the scanner contract, traced as
// a scanner service is, and returns its URL.
func rtServeScanner(t *testing.T, scanner scan.Scanner) string {
	t.Helper()
	handler := scanservice.NewHandler(scanner, 64, t.TempDir(), scanservice.WithRouteMiddleware(telemetry.Route))
	served := httptest.NewServer(handler)
	t.Cleanup(served.Close)
	return served.URL
}

// rtCritical is the vulnerability the scenarios are about.
func rtCritical(id string) scan.VulnerabilityFinding {
	score := 9.8
	return scan.VulnerabilityFinding{
		PackageName: "openssl", PackageVersion: "1.1.1", PURL: "pkg:apk/alpine/openssl@1.1.1", CVE: id,
		CVSSScore: &score, CVSSVector: "AV:N/AC:L/PR:N/UI:N/S:U/C:H/I:H/A:H", Severity: "CRITICAL", RatingSource: "nvd",
		Summary: "a flaw in openssl",
	}
}

// rtEverywhere reports the same vulnerabilities for every request and platform.
func rtEverywhere(ids ...string) func(scan.Request, string) []scan.VulnerabilityFinding {
	return func(scan.Request, string) []scan.VulnerabilityFinding {
		findings := make([]scan.VulnerabilityFinding, 0, len(ids))
		for _, id := range ids {
			findings = append(findings, rtCritical(id))
		}
		return findings
	}
}

// rtRegistry is a registry in a container behind a front that counts what is asked of it.
type rtRegistry struct {
	// address is the host and port of the front: what repository specifications and
	// image references name.
	address string

	mu    sync.Mutex
	paths []string
}

// rtRegistryImage is the registry the integration tests of the bindings run against.
const rtRegistryImage = "registry:3.0.0"

// rtStartRegistry starts an OCI registry that is reachable over plain HTTP without
// credentials, behind a front that records every request.
func rtStartRegistry(t *testing.T) *rtRegistry {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	container, err := registry.Run(ctx, rtRegistryImage)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, testcontainers.TerminateContainer(container)) })
	address, err := container.HostAddress(ctx)
	require.NoError(t, err)

	upstream, err := url.Parse("http://" + address)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(upstream)
	proxy.ErrorLog = slog.NewLogLogger(slog.DiscardHandler, slog.LevelError)
	c := &rtRegistry{}
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.mu.Lock()
		c.paths = append(c.paths, r.Method+" "+r.URL.Path)
		c.mu.Unlock()
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(front.Close)
	c.address = strings.TrimPrefix(front.URL, "http://")
	return c
}

// requests returns how many requests the registry got for paths below /v2/<prefix>.
func (c *rtRegistry) requests(prefix string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, path := range c.paths {
		if strings.Contains(path, " /v2/"+prefix) {
			n++
		}
	}
	return n
}

// fetched returns how often the content with a digest (its hex) was downloaded.
func (c *rtRegistry) fetched(hex string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, path := range c.paths {
		if strings.HasPrefix(path, http.MethodGet+" ") && strings.HasSuffix(path, "/blobs/sha256:"+hex) {
			n++
		}
	}
	return n
}

// specification is the repository specification of the component repository in the
// registry.
func (c *rtRegistry) specification() []byte {
	return fmt.Appendf(nil, `{"type":"OCIRepository/v1","baseUrl":"http://%s","subPath":"components"}`, c.address)
}

// rtPublisher writes component versions into a repository the way the service reads them.
type rtPublisher struct {
	t             *testing.T
	client        *ocmaccess.Client
	specification []byte
}

// rtNewPublisher returns a publisher for the component repository of a registry.
func rtNewPublisher(t *testing.T, c *rtRegistry) *rtPublisher {
	t.Helper()
	return rtNewPublisherOf(t, c.specification(), c.address)
}

// rtNewArchivePublisher returns a publisher for a component repository in a directory
// (an archive in the common transport format), and the specification a scan policy
// names that repository with.
func rtNewArchivePublisher(t *testing.T) (*rtPublisher, []byte) {
	t.Helper()
	path := t.TempDir()
	writing := fmt.Appendf(nil, `{"type":"CommonTransportFormat/v1","filePath":%q,"accessMode":"readwrite"}`, path)
	return rtNewPublisherOf(t, writing), fmt.Appendf(nil, `{"type":"CommonTransportFormat/v1","filePath":%q}`, path)
}

// rtNewPublisherOf returns a publisher for the repository with a specification; hosts
// are the registries it reaches without TLS.
func rtNewPublisherOf(t *testing.T, specification []byte, hosts ...string) *rtPublisher {
	t.Helper()
	document := "type: generic.config.ocm.software/v1\nconfigurations:\n"
	if len(hosts) > 0 {
		document += "  - type: http.config.ocm.software/v1alpha1\n    hosts:\n"
		for _, host := range hosts {
			document += fmt.Sprintf("      %q:\n        plainHTTP: true\n", host)
		}
	}
	var cfg genericv1.Config
	require.NoError(t, genericv1.Scheme.Decode(strings.NewReader(document), &cfg))
	plugins, err := ocmplugins.NewPluginManager(t.Context(), &cfg, slog.New(slog.DiscardHandler), ocmplugins.WithTempDir(t.TempDir()))
	require.NoError(t, err)
	graph, err := ocmplugins.NewCredentialGraph(t.Context(), &cfg, plugins)
	require.NoError(t, err)
	client, err := ocmaccess.New(ocmaccess.Options{Config: &cfg, Plugins: plugins, Credentials: graph})
	require.NoError(t, err)
	return &rtPublisher{t: t, client: client, specification: specification}
}

// rtVersion is a component rtVersion a test publishes.
type rtVersion struct {
	p             *rtPublisher
	name, version string
	repo          repository.ComponentVersionRepository
	resources     []descriptor.Resource
	references    []descriptor.Reference
}

// component starts a component version.
func (p *rtPublisher) component(name, componentVersion string) *rtVersion {
	p.t.Helper()
	resolver, err := p.client.Resolver(p.t.Context(), p.specification)
	require.NoError(p.t, err)
	repo, err := resolver.GetComponentVersionRepositoryForComponent(p.t.Context(), name, componentVersion)
	require.NoError(p.t, err)
	return &rtVersion{p: p, name: name, version: componentVersion, repo: repo}
}

// rtSHA256Digest is the digest a descriptor declares for content.
func rtSHA256Digest(normalisation, hex string) *descriptor.Digest {
	return &descriptor.Digest{HashAlgorithm: "SHA-256", NormalisationAlgorithm: normalisation, Value: hex}
}

// blob adds content that is stored with the component version as a resource. With
// declared the descriptor names the digest of the content; without, the service has to
// find it out.
func (v *rtVersion) blob(name, data string, declared bool, labels ...descriptor.Label) *rtVersion {
	v.p.t.Helper()
	contentDigest := digest.FromString(data)
	res := &descriptor.Resource{
		ElementMeta: descriptor.ElementMeta{ObjectMeta: descriptor.ObjectMeta{Name: name, Version: v.version, Labels: labels}},
		Type:        "blob",
		Relation:    descriptor.LocalRelation,
		Access:      &v2.LocalBlob{LocalReference: contentDigest.String(), MediaType: "application/octet-stream"},
	}
	added, err := v.repo.AddLocalResource(v.p.t.Context(), v.name, v.version, res, inmemory.New(strings.NewReader(data)))
	require.NoError(v.p.t, err)
	if declared {
		added.Digest = rtSHA256Digest("genericBlobDigest/v1", contentDigest.Encoded())
	} else {
		added.Digest = nil
	}
	v.resources = append(v.resources, *added)
	return v
}

// image adds an image of a registry as a resource, with the digest of its index.
func (v *rtVersion) image(name, reference string, index ociImageSpecV1.Descriptor) *rtVersion {
	v.resources = append(v.resources, descriptor.Resource{
		ElementMeta: descriptor.ElementMeta{ObjectMeta: descriptor.ObjectMeta{Name: name, Version: v.version}},
		Type:        "ociImage",
		Relation:    descriptor.ExternalRelation,
		Digest:      rtSHA256Digest("ociArtifactDigest/v1", index.Digest.Encoded()),
		Access: &ociaccessv1.OCIImage{
			Type:           ocmruntime.NewVersionedType("OCIImage", "v1"),
			ImageReference: reference,
		},
	})
	return v
}

// referencing adds a reference to another component version.
func (v *rtVersion) referencing(name, componentVersion string) *rtVersion {
	v.references = append(v.references, descriptor.Reference{
		ElementMeta: descriptor.ElementMeta{ObjectMeta: descriptor.ObjectMeta{Name: name[strings.LastIndex(name, "/")+1:], Version: componentVersion}},
		Component:   name,
	})
	return v
}

// publish stores the component version.
func (v *rtVersion) publish() {
	v.p.t.Helper()
	require.NoError(v.p.t, v.repo.AddComponentVersion(v.p.t.Context(), &descriptor.Descriptor{
		Meta: descriptor.Meta{Version: "v2"},
		Component: descriptor.Component{
			ComponentMeta: descriptor.ComponentMeta{ObjectMeta: descriptor.ObjectMeta{Name: v.name, Version: v.version}},
			Provider:      descriptor.Provider{Name: "example.org"},
			Resources:     v.resources,
			References:    v.references,
		},
	}))
}

// digestOf returns the digest the published resource with a name declares, as artifacts
// are named.
func (v *rtVersion) digestOf(name string) string {
	for i := range v.resources {
		if v.resources[i].Name == name {
			return scan.DigestString(v.resources[i].Digest)
		}
	}
	require.FailNow(v.p.t, "no resource "+name)
	return ""
}

// rtPlatformImage describes one platform of a multi-platform image.
type rtPlatformImage struct {
	os, architecture string
	// sbom says that the image has an SBOM attestation.
	sbom bool
}

func (p rtPlatformImage) String() string { return p.os + "/" + p.architecture }

// rtPushImage stores a multi-platform image under address/name:tag, in the layout buildx
// produces: one image manifest per platform and, for the platforms that have one, an
// attestation manifest with an SPDX document. It returns the reference of the image and
// the descriptor of its index.
func rtPushImage(t *testing.T, c *rtRegistry, name, tag string, platforms ...rtPlatformImage) (string, ociImageSpecV1.Descriptor) {
	t.Helper()
	ctx := t.Context()
	repo, err := remote.NewRepository(c.address + "/" + name)
	require.NoError(t, err)
	repo.Registry.PlainHTTP = true

	pushBytes := func(mediaType string, raw []byte) ociImageSpecV1.Descriptor {
		desc := content.NewDescriptorFromBytes(mediaType, raw)
		require.NoError(t, repo.Push(ctx, desc, bytes.NewReader(raw)))
		return desc
	}
	pushJSON := func(mediaType string, value any) ociImageSpecV1.Descriptor {
		raw, err := json.Marshal(value, ocmruntime.JSONOptions)
		require.NoError(t, err)
		return pushBytes(mediaType, raw)
	}

	var entries []ociImageSpecV1.Descriptor
	for _, p := range platforms {
		platform := ociImageSpecV1.Platform{OS: p.os, Architecture: p.architecture}
		layer := pushBytes(ociImageSpecV1.MediaTypeImageLayer, []byte("the layer of "+name+" for "+p.String()))
		config := pushJSON(ociImageSpecV1.MediaTypeImageConfig, map[string]any{
			"architecture": p.architecture,
			"os":           p.os,
			"rootfs":       map[string]any{"type": "layers", "diff_ids": []string{layer.Digest.String()}},
		})
		image := pushJSON(ociImageSpecV1.MediaTypeImageManifest, ociImageSpecV1.Manifest{
			Versioned: specs.Versioned{SchemaVersion: 2},
			MediaType: ociImageSpecV1.MediaTypeImageManifest,
			Config:    config,
			Layers:    []ociImageSpecV1.Descriptor{layer},
		})
		image.Platform = &platform
		entries = append(entries, image)
		if !p.sbom {
			continue
		}

		statement := pushJSON("application/vnd.in-toto+json", map[string]any{
			"_type":         "https://in-toto.io/Statement/v0.1",
			"predicateType": repository.PredicateTypeSPDX,
			"predicate":     map[string]any{"spdxVersion": "SPDX-2.3", "name": p.String()},
		})
		statement.Annotations = map[string]string{"in-toto.io/predicate-type": repository.PredicateTypeSPDX}
		attestationConfig := pushJSON(ociImageSpecV1.MediaTypeImageConfig, map[string]any{
			"architecture": "unknown", "os": "unknown", "attested": p.String(),
		})
		attestation := pushJSON(ociImageSpecV1.MediaTypeImageManifest, ociImageSpecV1.Manifest{
			Versioned: specs.Versioned{SchemaVersion: 2},
			MediaType: ociImageSpecV1.MediaTypeImageManifest,
			Config:    attestationConfig,
			Layers:    []ociImageSpecV1.Descriptor{statement},
		})
		attestation.Annotations = map[string]string{
			"vnd.docker.reference.type":   "attestation-manifest",
			"vnd.docker.reference.digest": image.Digest.String(),
		}
		attestation.Platform = &ociImageSpecV1.Platform{OS: "unknown", Architecture: "unknown"}
		entries = append(entries, attestation)
	}

	index := pushJSON(ociImageSpecV1.MediaTypeImageIndex, ociImageSpecV1.Index{
		Versioned: specs.Versioned{SchemaVersion: 2},
		MediaType: ociImageSpecV1.MediaTypeImageIndex,
		Manifests: entries,
	})
	require.NoError(t, repo.Tag(ctx, index, tag))
	return c.address + "/" + name + ":" + tag, index
}

// rtPolicySpec is the spec of a scan policy for a component of a repository.
func rtPolicySpec(specification []byte, component string, change func(spec *odgv2.ScanPolicySpec)) odgv2.ScanPolicySpec {
	spec := odgv2.ScanPolicySpec{Repository: specification, Component: component}
	if change != nil {
		change(&spec)
	}
	return spec
}

// rtPutPolicy stores a scan policy the way the API does: the spec in its normal form.
func rtPutPolicy(t *testing.T, db *storetest.DB, id, tenant string, spec odgv2.ScanPolicySpec, traceparent string) *store.Policy {
	t.Helper()
	raw, err := json.Marshal(spec, ocmruntime.JSONOptions)
	require.NoError(t, err)
	policy, _, err := db.Store.PutPolicy(t.Context(), store.PolicyInput{ID: id, Tenant: tenant, Spec: raw, Traceparent: traceparent})
	require.NoError(t, err)
	return policy
}

// rtExpandNow makes a policy due for expansion, as the passing of its resolve interval
// would.
func rtExpandNow(t *testing.T, db *storetest.DB, id string) {
	t.Helper()
	db.Exec(t, `UPDATE scan_policies SET next_expand_at = now() - interval '1 hour' WHERE id = $1`, id)
}

// rtBuiltinPolicy does what the first start of a service does to a database: it creates
// the partitions of the history and puts the built-in triage policy in force. A test
// that stores scans and findings before it starts a service needs both.
func rtBuiltinPolicy(t *testing.T, db *storetest.DB) {
	t.Helper()
	require.NoError(t, db.Store.EnsurePartitions(t.Context()))
	policy, err := server.ProposedTriagePolicy(&genericv1.Config{})
	require.NoError(t, err)
	_, err = db.Store.EnsureTriagePolicy(t.Context(), policy, "a test")
	require.NoError(t, err)
}

// rtCount returns the number a query counts.
func rtCount(t *testing.T, db *storetest.DB, query string, args ...any) int {
	t.Helper()
	return int(storetest.Value[int64](t, db, query, args...))
}

// rtQueueIsEmpty waits until the work queue holds no task that is not failed.
func rtQueueIsEmpty(t *testing.T, db *storetest.DB) {
	t.Helper()
	eventually(t, func(c *assert.CollectT) {
		open, err := rtCountRows(db, `SELECT count(*) FROM scan_tasks WHERE state <> 'failed'`)
		require.NoError(c, err)
		assert.Zero(c, open)
	}, "the queue was not worked off")
}

// rtCountRows counts without failing the test, for conditions that are waited for.
func rtCountRows(db *storetest.DB, query string, args ...any) (int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	var n int64
	err := db.Pool.QueryRow(ctx, query, args...).Scan(&n)
	return int(n), err
}

// rtAfterClock waits until the clock of the database has passed a time by a margin. The
// clock of a test database may step back a second; what a test orders by "before" and
// "after" a point in time needs that much room.
func rtAfterClock(t *testing.T, db *storetest.DB, point time.Time) {
	t.Helper()
	eventually(t, func(c *assert.CollectT) {
		assert.True(c, db.Now(t).After(point.Add(3*time.Second)))
	}, "the clock of the database did not pass the point")
}
