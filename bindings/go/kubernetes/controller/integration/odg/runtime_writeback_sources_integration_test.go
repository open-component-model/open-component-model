package odg_test

import (
	"context"
	"encoding/json/v2"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	odgv2 "ocm.software/open-component-model/bindings/go/kubernetes/controller/api/odg/v2"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store"
	"ocm.software/open-component-model/bindings/go/kubernetes/controller/internal/odg/store/storetest"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/scan/bdba"
	"ocm.software/open-component-model/bindings/go/scan/bdba/bdbatest"
	"ocm.software/open-component-model/bindings/go/scan/blackduck"
	"ocm.software/open-component-model/bindings/go/scan/blackduck/blackducktest"
	"ocm.software/open-component-model/bindings/go/triage"
)

// rtTriage is the triage state a source holds for the vulnerability of the test, as far
// as the service could have written it: what a person set there is told by who.
type rtTriage struct {
	status, comment, by string
}

// rtSource is one source of Test_Integration_WritebackToSources: a scanner of the
// repository in front of a server that speaks the REST API of its product.
type rtSource struct {
	// name is the name of the scanner and the datasource of its findings.
	name string
	// open is the status of the source for a finding nobody decided about, decided the
	// one the triage policy of the test maps a rescoring to NONE to.
	open, decided string
	// user is who the source records a state under that was written through its API.
	user string
	// held returns the states the source holds for the vulnerability, the newest last;
	// none when it holds its open state and no more.
	held func(t *testing.T) []rtTriage
	// writes returns how often the source was asked to change a state.
	writes func() int
	// person has somebody set a state at the source, and returns it.
	person func(t *testing.T) rtTriage
}

// rtSourcesEnv is what the test works with.
type rtSourcesEnv struct {
	*rtWritebackEnv
	artifact int64
}

// finding returns the vulnerability of the test as the API shows it for a source, in
// the usage of the first tenant.
func (env *rtSourcesEnv) finding(c *assert.CollectT, source string) odgv2.Finding {
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	answer, err := env.api.QueryFindingsWithResponse(ctx, odgv2.QueryFindingsRequest{PolicyID: "team-a.app", Datasources: []string{source}})
	require.NoError(c, err)
	require.Equal(c, http.StatusOK, answer.StatusCode(), "%s", answer.Body)
	for _, finding := range answer.JSON200.Findings {
		if finding.Type == string(scan.FindingTypeVulnerability) && strings.HasSuffix(finding.Key, "|"+rtCVE) {
			return finding
		}
	}
	require.Fail(c, "the API shows no finding "+rtCVE+" of "+source)
	return odgv2.Finding{}
}

// shown waits until the API shows what the source is to hold, what was written there
// last ("-" for nothing yet) and what the source itself says, and returns the finding.
func (env *rtSourcesEnv) shown(source, desired, written string, external rtTriage, automated bool) odgv2.Finding {
	env.t.Helper()
	var finding odgv2.Finding
	eventually(env.t, func(c *assert.CollectT) {
		finding = env.finding(c, source)
		require.NotNil(c, finding.SourceWriteback, "the triage policy writes to the source")
		assert.Equal(c, desired, finding.SourceWriteback.DesiredStatus)
		if written == "-" {
			assert.Nil(c, finding.SourceWriteback.WrittenStatus)
		} else {
			require.NotNil(c, finding.SourceWriteback.WrittenStatus)
			assert.Equal(c, written, *finding.SourceWriteback.WrittenStatus)
			assert.NotNil(c, finding.SourceWriteback.WrittenAt)
		}
		assert.Empty(c, finding.SourceWriteback.Error)
		require.NotNil(c, finding.ExternalAssessment)
		assert.Equal(c, external.status, finding.ExternalAssessment.Status)
		assert.Equal(c, external.comment, finding.ExternalAssessment.Comment)
		assert.Equal(c, automated, finding.ExternalAssessment.Automated)
	}, "the API does not show the state of the finding of "+source)
	return finding
}

// reread has a scanner read the artifact again, as its resync does when its interval
// has passed.
func (env *rtSourcesEnv) reread(scanner string) {
	env.t.Helper()
	rtMatch(env.t, env.db, scanner, env.artifact, store.PriorityHigh)
}

// Test_Integration_WritebackToSources is the acceptance of writing triage decisions
// back: the service of the binary (API, scheduler and dispatcher) with the two scanners
// of the repository whose sources keep a triage state of their own, each served
// through the handler of the scanner contract as its binary serves it, in front of a
// server that speaks the REST API of its product. The Black Duck scanner talks to
// blackducktest and is given the SBOMs the other scanner stored; the BDBA scanner
// talks to bdbatest and is given the content.
//
// One component is used by two tenants, the triage policy maps a rescoring to NONE to
// a status of each source, and write-back is enabled for both scanners. For each
// source the test pins: its findings arrive, read through the standard format the
// source exports; the decision of one tenant changes nothing at the source; when both
// tenants decided, the source holds the mapped status with the comment that marks it
// as written by Open Delivery Gear, and the scan that reads it back reports it as set
// by automation, with what was written shown beside it; a decision that is revoked
// puts the source back to its open state; and what a person sets at the source
// afterwards is not written over until the decision here changes.
func Test_Integration_WritebackToSources(t *testing.T) {
	base := &rtWritebackEnv{t: t, db: storetest.New(t)}
	base.drive = rtStoreDriver{base.db}
	publisher, repository := rtNewArchivePublisher(t)
	published := publisher.component(rtAppComponent, "1.0.0").blob("img", "the image of 1.0.0", true)
	published.publish()
	base.digest = published.digestOf("img")
	base.spec = rtPolicySpec(repository, rtAppComponent, nil)
	hex := strings.TrimPrefix(base.digest, "sha256:")
	env := &rtSourcesEnv{rtWritebackEnv: base}
	const vector = "AV:N/AC:L/PR:N/UI:N/S:U/C:H/I:H/A:H"
	transport := &http.Transport{}
	t.Cleanup(transport.CloseIdleConnections)
	talking := &http.Client{Transport: transport, Timeout: time.Minute}

	// BDBA: what it finds in everything it is given, and the scanner in front of it.
	binaries := bdbatest.New(t)
	binaries.SetComponents(bdbatest.Component{
		Name: "openssl", Version: "1.1.1", PURL: "pkg:apk/alpine/openssl@1.1.1", Licenses: []string{"OpenSSL"},
		Vulnerabilities: []bdbatest.Vulnerability{{CVE: rtCVE, CVSS2: 7.5, CVSS3: 9.8, Vector3: vector, Summary: "a flaw in openssl"}},
	})
	binaryClient, err := bdba.NewClient(binaries.URL, binaries.APIToken, talking)
	require.NoError(t, err)
	binaryScanner := bdba.New(binaryClient, binaries.Group, bdba.WithPollInterval(10*time.Millisecond), bdba.WithTempDir(t.TempDir()))
	require.NoError(t, binaryScanner.Connect(t.Context()))
	// product returns the one product BDBA keeps for the artifact.
	product := func(t *testing.T) int {
		t.Helper()
		products := binaries.Products(map[string]string{bdba.CustomDataDigest: hex})
		require.Len(t, products, 1, "one product for the artifact, which has no platforms")
		return products[0].ID
	}

	// Black Duck: what it knows of the components it is given, and its scanner.
	nine := 9.8
	const project = "odg"
	components := blackducktest.New(t)
	components.SetFindings(blackducktest.Finding{
		Component: "openssl", Version: "1.1.1", ID: rtCVE, BaseScore: &nine, Severity: "CRITICAL", Vector: "CVSS:3.1/" + vector,
		Description: "a flaw in openssl",
	})
	componentClient, err := blackduck.NewClient(components.URL, components.APIToken, talking)
	require.NoError(t, err)
	componentScanner := blackduck.New(componentClient, blackduck.WithPollInterval(10*time.Millisecond), blackduck.WithFeedOverlap(rtFeedOverlap))
	require.NoError(t, componentScanner.Connect(t.Context()))

	sources := []rtSource{
		{
			name: bdba.Name, open: bdba.StatusUntriaged, decided: "OT", user: bdbatest.APIUser,
			held: func(t *testing.T) []rtTriage {
				t.Helper()
				var held []rtTriage
				for _, triage := range binaries.Triages(product(t)) {
					assert.Equal(t, bdbatest.ScopeProduct, triage.Scope, "a triage is for the product of the artifact, and for nothing else")
					assert.Equal(t, rtCVE, triage.CVE)
					held = append(held, rtTriage{status: triage.Reason, comment: triage.Description, by: triage.By})
				}
				return held
			},
			writes: func() int {
				return binaries.Count(http.MethodPost, "/api-v2/triages") + binaries.Count(http.MethodPatch, "/api-v2/triages") + binaries.Count(http.MethodDelete, "/api-v2/triages")
			},
			person: func(t *testing.T) rtTriage {
				t.Helper()
				set := rtTriage{status: "WF", comment: "accepted by the product owner", by: "jane@example.com"}
				binaries.Triage(product(t), "openssl", rtCVE, bdbatest.Triage{Reason: set.status, Description: set.comment, By: set.by})
				return set
			},
		},
		{
			name: "blackduck", open: blackduck.StatusNew, decided: "NOT_AFFECTED", user: "",
			held: func(t *testing.T) []rtTriage {
				t.Helper()
				// Black Duck holds one remediation per vulnerable component: the last
				// one it was asked to set, unless that is its open state.
				updates := components.Updates()
				if len(updates) == 0 {
					return nil
				}
				last := updates[len(updates)-1]
				assert.Empty(t, last.Refused)
				assert.Equal(t, project, last.Project)
				assert.Equal(t, hex, last.Version, "the version of the project that the digest of the artifact names")
				assert.Equal(t, rtCVE, last.ID)
				if last.Status == blackduck.StatusNew && last.Comment == "" {
					return nil
				}
				return []rtTriage{{status: last.Status, comment: last.Comment}}
			},
			writes: func() int { return len(components.Updates()) },
			person: func(t *testing.T) rtTriage {
				t.Helper()
				set := rtTriage{status: "IGNORED", comment: "accepted by the product owner", by: "jane"}
				components.Remediate(project, hex, "openssl", rtCVE, blackducktest.Remediation{Status: set.status, Comment: set.comment, By: set.by})
				return set
			},
		},
	}

	mapping := make([]any, 0, len(sources))
	for _, source := range sources {
		mapping = append(mapping, entry{"source": source.name, "open": source.open, "statuses": entry{"NONE": source.decided}})
	}
	env.running = rtStartScanning(t, env.db, rtQuickScheduler, rtWritebackDispatcher(), []string{"api", "scheduler", "dispatcher"},
		entry{"type": "triage.config.ocm.software/v1alpha1", "writeback": mapping},
		rtScanEntry(nil,
			rtScannerEntry(bdba.Name, rtServeScanner(t, binaryScanner), entry{"writeback": true, "resyncInterval": "1h"}),
			rtScannerEntry("blackduck", rtServeScanner(t, componentScanner), entry{"sbomFrom": bdba.Name, "writeback": true, "resyncInterval": "1h"})))
	env.api, err = odgv2.NewClientWithResponses(env.running.URL)
	require.NoError(t, err)
	for _, source := range sources {
		eventually(t, func(c *assert.CollectT) {
			recorded, err := env.db.Store.ScannerWriteback(context.WithoutCancel(t.Context()), source.name)
			require.NoError(c, err)
			assert.True(c, recorded)
		}, "that decisions are written back through "+source.name+" was not recorded")
	}

	env.policy("team-a")
	env.policy("team-b")
	env.artifact = storetest.Value[int64](t, env.db, `SELECT id FROM artifacts WHERE digest = $1`, env.digest)
	neutral := rtTriage{comment: rtNeutral}

	t.Run("the findings of both sources arrive, read from what the sources export", func(t *testing.T) {
		require.Len(t, binaries.Uploads(), 1, "the artifact both tenants use is given to BDBA once")
		require.Len(t, components.Imports(), 1, "and its inventory to Black Duck once")
		assert.Equal(t, hex, components.Imports()[0].Version)

		listed, err := env.api.ListScannersWithResponse(t.Context())
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, listed.StatusCode(), "%s", listed.Body)
		require.Len(t, listed.JSON200.Scanners, 2)
		for _, scanner := range listed.JSON200.Scanners {
			assert.True(t, scanner.Writeback, scanner.Name)
			assert.Zero(t, scanner.Pending+scanner.Running+scanner.Failed, scanner.Name)
		}

		details := func(scanner string) map[string]string {
			var kept map[string]string
			raw := storetest.Value[string](t, env.db, `SELECT details::text FROM scans WHERE scanner = $1 AND status = 'succeeded' ORDER BY id LIMIT 1`, scanner)
			require.NoError(t, json.Unmarshal([]byte(raw), &kept))
			return kept
		}
		data := func(finding odgv2.Finding) map[string]any {
			var members map[string]any
			require.NoError(t, json.Unmarshal(finding.Data, &members))
			return members
		}

		// BDBA: from its CycloneDX export, which names the source of the rating and
		// the package URL; its own format has neither.
		var binary odgv2.Finding
		eventually(t, func(c *assert.CollectT) { binary = env.finding(c, bdba.Name) }, "the finding of BDBA did not arrive")
		assert.Equal(t, "openssl|1.1.1|"+rtCVE, binary.Key)
		assert.Equal(t, "CRITICAL", binary.Severity)
		assert.Equal(t, "NVD", data(binary)["rating_source"])
		assert.Equal(t, "pkg:apk/alpine/openssl@1.1.1", data(binary)["purl"])
		assert.NotContains(t, details(bdba.Name), bdba.DetailWithoutExport)
		assert.NotContains(t, details(bdba.Name), bdba.DetailWithoutTriageExport)
		assert.Equal(t, "1", details(bdba.Name)[bdba.DetailUploaded])

		// Black Duck: the vulnerable component it lists, with the vector and the
		// advisory its CycloneDX report adds.
		var component odgv2.Finding
		eventually(t, func(c *assert.CollectT) { component = env.finding(c, "blackduck") }, "the finding of Black Duck did not arrive")
		assert.Equal(t, "openssl|1.1.1|"+rtCVE, component.Key)
		assert.Equal(t, "CRITICAL", component.Severity)
		assert.Equal(t, []any{"https://nvd.nist.gov/vuln/detail/" + rtCVE}, data(component)["urls"], "from the report")
		assert.NotNil(t, data(component)["cvss"], "the vector of the report")
		assert.Equal(t, blackduck.DefaultReport, details("blackduck")[blackduck.DetailReport])
		assert.Equal(t, "1", details("blackduck")[blackduck.DetailReportFindings])
		assert.NotContains(t, details("blackduck"), blackduck.DetailReportFallback)

		for _, source := range sources {
			env.shown(source.name, source.open, "-", rtTriage{status: source.open}, true)
			assert.Empty(t, source.held(t), source.name)
		}
	})

	var ofB string
	t.Run("the decision of one tenant changes nothing at either source", func(t *testing.T) {
		env.decide("team-a", rtCVE, triage.ScopeArtefact, "not reachable in the product of team-a")
		for _, source := range sources {
			eventually(t, func(c *assert.CollectT) {
				assert.Equal(c, "NONE", env.finding(c, source.name).EffectiveSeverity, "the decision holds for the usage of the tenant")
			}, "the rescoring does not apply to the finding of "+source.name)
			env.shown(source.name, source.open, "-", rtTriage{status: source.open}, true)
		}
		require.Never(t, func() bool { return sources[0].writes()+sources[1].writes() != 0 }, rtShortQuiet, 20*time.Millisecond,
			"the decision of one tenant reached a source")
		for _, source := range sources {
			assert.Empty(t, source.held(t), source.name)
		}
		assert.Empty(t, env.tasks())
	})

	t.Run("when both tenants decided, each source holds the status the policy maps the decision to, marked as written", func(t *testing.T) {
		ofB = env.decide("team-b", rtCVE, triage.ScopeArtefact, "not reachable in the product of team-b")
		for _, source := range sources {
			eventually(t, func(c *assert.CollectT) {
				assert.Equal(c, 1, source.writes())
			}, source.name+" was not written to")
		}
		env.settled()
		for _, source := range sources {
			wanted := rtTriage{status: source.decided, comment: neutral.comment, by: source.user}
			assert.Equal(t, []rtTriage{wanted}, source.held(t), "%s holds the mapped status; the comment says who wrote it, and nothing a tenant said", source.name)
			assert.True(t, strings.HasPrefix(wanted.comment, scan.WrittenAssessmentPrefix))

			// The artifact was read again, and the source reports what was written
			// as set by automation: it is shown, and decides nothing here.
			finding := env.shown(source.name, source.decided, source.decided, rtTriage{status: source.decided, comment: neutral.comment}, true)
			assert.False(t, finding.ExternalAssessment.Applied, source.name)
			assert.Equal(t, "NONE", finding.EffectiveSeverity, source.name)
			assert.Equal(t, 1, rtCount(t, env.db, `SELECT count(*) FROM scans WHERE scanner = $1 AND kind = 'match' AND cause = $2 AND status = 'succeeded'`,
				source.name, store.CauseWriteback), "%s was read again once, because something was written", source.name)
			assert.Equal(t, 1, source.writes(), "what %s reports as written is not written again", source.name)
		}
		assert.Equal(t, 2, env.drive.events(t, store.EventSourceWritebackWritten), "one write per source is in the history")
		assert.Empty(t, env.tasks())
		assert.Len(t, binaries.Uploads(), 1, "nothing was uploaded again for any of this")
		assert.Len(t, components.Imports(), 1)
	})

	t.Run("a decision that is revoked puts each source back to its open state", func(t *testing.T) {
		env.drive.revoke(t, ofB)
		for _, source := range sources {
			eventually(t, func(c *assert.CollectT) {
				assert.Equal(c, 2, source.writes())
			}, "what was written to "+source.name+" was not taken back")
		}
		env.settled()
		for _, source := range sources {
			assert.Empty(t, source.held(t), "%s holds its open state again: what was written is gone", source.name)
			finding := env.shown(source.name, source.open, source.open, rtTriage{status: source.open}, true)
			assert.Equal(t, "NONE", finding.EffectiveSeverity, "the decision of the other tenant still holds for its usage")
		}
		assert.Equal(t, 4, env.drive.events(t, store.EventSourceWritebackWritten))
	})

	t.Run("what a person sets at a source afterwards is shown and not written over, until the decision here changes", func(t *testing.T) {
		set := map[string]rtTriage{}
		for _, source := range sources {
			set[source.name] = source.person(t)
			env.reread(source.name)
		}
		env.settled()
		for _, source := range sources {
			person := set[source.name]
			finding := env.shown(source.name, source.open, source.open, rtTriage{status: person.status, comment: person.comment}, false)
			assert.False(t, finding.ExternalAssessment.Automated, "%s: the decision of a person", source.name)
		}
		require.Never(t, func() bool { return sources[0].writes() != 2 || sources[1].writes() != 2 }, rtShortQuiet, 20*time.Millisecond,
			"the service wrote again because a source says something else than it wrote")
		assert.Empty(t, env.tasks())

		// Both tenants have decided again: what the service wants the sources to hold
		// has changed, and is written.
		ofB = env.decide("team-b", rtCVE, triage.ScopeArtefact, "still not reachable in the product of team-b")
		for _, source := range sources {
			eventually(t, func(c *assert.CollectT) {
				assert.Equal(c, 3, source.writes())
			}, source.name+" was not written to when the decision changed")
		}
		env.settled()
		for _, source := range sources {
			held := source.held(t)
			require.NotEmpty(t, held, source.name)
			assert.Equal(t, rtTriage{status: source.decided, comment: neutral.comment, by: source.user}, held[len(held)-1], source.name)
			env.shown(source.name, source.decided, source.decided, rtTriage{status: source.decided, comment: neutral.comment}, true)
		}
		// BDBA keeps the triage of the person beside the one that was written: the
		// scanner changes and removes only what it wrote itself. Black Duck holds one
		// remediation per vulnerability, which the decision replaced.
		person := set[bdba.Name]
		assert.Equal(t, []rtTriage{person, {status: "OT", comment: neutral.comment, by: bdbatest.APIUser}}, sources[0].held(t))
	})
}
