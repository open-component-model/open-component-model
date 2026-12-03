// Package componentversion implements "ocm scan component-version": it resolves a
// component version, scans its resources with a scanner and triages what the scanner
// finds, all in this process. The scanning is done by the scan library and the triage
// by the triage library; the command only connects them to the repositories, the
// credentials and the configuration of the CLI.
package componentversion

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/sync/errgroup"

	"ocm.software/open-component-model/bindings/go/cli/cmd/download/shared"
	ocmctx "ocm.software/open-component-model/bindings/go/cli/internal/context"
	"ocm.software/open-component-model/bindings/go/cli/internal/flags/enum"
	"ocm.software/open-component-model/bindings/go/oci/compref"
	ctfv1 "ocm.software/open-component-model/bindings/go/oci/spec/repository/v1/ctf"
	ociv1 "ocm.software/open-component-model/bindings/go/oci/spec/repository/v1/oci"
	"ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/scan/grype"
	"ocm.software/open-component-model/bindings/go/scan/license"
	"ocm.software/open-component-model/bindings/go/scan/trivy"
	"ocm.software/open-component-model/bindings/go/triage"
	"ocm.software/open-component-model/bindings/go/triage/exchange"
	triagev1alpha1 "ocm.software/open-component-model/bindings/go/triage/spec/config/v1alpha1"
	"ocm.software/open-component-model/bindings/go/triage/vex"
)

const (
	FlagIdentity       = "identity"
	FlagType           = "type"
	FlagRecursive      = "recursive"
	FlagScanner        = "scanner"
	FlagSBOMFrom       = "sbom-from"
	FlagMode           = "mode"
	FlagRescorings     = "rescorings"
	FlagRescoringScope = "rescoring-scope"
	FlagSkipDBUpdate   = "skip-db-update"
	FlagJavaDB         = "java-db"
	FlagConcurrency    = "concurrency"
	FlagOutput         = "output"
	FlagFailOn         = "fail-on"
)

// DefaultConcurrency is the number of resources scanned at the same time.
const DefaultConcurrency = 2

func New() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "component-version {reference}",
		Aliases: []string{"cv", "component-versions", "cvs", "componentversion", "componentversions", "component", "components", "comp", "comps", "c"},
		Short:   "Scan the resources of a component version for compliance findings",
		Args:    cobra.ExactArgs(1),
		Long: fmt.Sprintf(`Scan the resources of a component version for compliance findings, such as known
vulnerabilities, and assess what is found.

Everything happens in this process, with the configuration and the credentials of the CLI:
the component version is resolved, its resources are downloaded and handed to a scanner, and
the findings are categorised by the triage policy. No service and no database is involved,
and nothing is stored.

The format of a component reference is:

	[type::]{repository}/[valid-prefix]/{component}[:version][@digest]

For valid prefixes {%[1]s|none} are available. If <none> is used, it defaults to %[1]q.
For known types, currently only {%[2]s} are supported, which can be shortened to {%[3]s}
respectively. Without a version the latest version of the component is scanned. See
"ocm get cv --help" for how a digest pins the component version.

The scanner is chosen with --scanner:

- "%[4]s" runs the trivy command, which must be on PATH, and reports vulnerabilities. Its
  vulnerability database is downloaded on the first run and updated when it is due. Its
  Java index database (about 1 GiB) is not: a resource that holds Java archives fails to
  scan until the command is run with --java-db, which downloads it as well.
- "%[5]s" runs the grype command, which must be on PATH, and reports vulnerabilities.
- "%[6]s" reads the licences of the packages from SBOMs, without any tool.
- Any other name is a scanner service configured under that name in a
  "scan.config.ocm.software" entry of the OCM configuration. Such an entry also takes
  precedence over the local scanner of the same name.

The local scanners are configured by "trivy.scanner.config.ocm.software" and
"grype.scanner.config.ocm.software" entries of the OCM configuration (binary, cacheDir,
database repositories, timeouts).

A scanner that only reads SBOMs (%[6]s) needs a second scanner that takes the inventory of
content: --sbom-from, by default what the scan configuration names for the scanner (sbomFrom),
else %[4]s. Its SBOMs are scanned, its findings are not reported.

An artifact with several platforms, such as a multi-arch image, is always scanned on every
platform; a finding lists the platforms it was found on. With --mode the scan can be told to
use SBOMs attached to a resource instead of its content: "sbom" fails for a resource unless
an SBOM covers every one of its platforms, "sbom_with_binary_fallback" scans the content
then. Producer SBOMs usually yield fewer findings than the content.

Findings are categorised by the triage policy of a "triage.config.ocm.software" entry of the
OCM configuration, or the built-in policy. Rescorings (--rescorings) change the effective
severity of findings. The file is one of:

- rescorings in the form an Open Delivery Gear service has them, each with its scope. One
  that says why a finding does not count ("justification", one of the status justifications
  of VEX) must be to a severity of value 0.
- a VEX document: OpenVEX 0.2.0, or a CycloneDX document whose vulnerabilities carry an
  analysis. A statement that says "not_affected" or "fixed" rescores the findings it is
  about to the severity of value 0 and keeps its justification; any other statement changes
  nothing. A statement about a product applies to the resource whose artifact the product
  is, by digest; one about a package alone applies wherever the package is found. How far
  such a rescoring reaches is given by --rescoring-scope; in one run that only matters for
  what the output says.

There is no history: every finding counts as discovered today, and due dates are relative
to today.

Beside the table and its JSON and YAML form, the output can be a document other tools read
(-o):

- "cyclonedx": one CycloneDX 1.6 BOM about the component version, with a component per
  resource, the packages findings were reported for nested in it, and the vulnerabilities
  with their analysis (state, justification, detail). Licences are licences of their
  package. A resource that was skipped or failed is a component whose properties say so.
- "openvex": an OpenVEX 0.2.0 document with a statement per vulnerability, the artifact of
  the resource as product and the package as subcomponent. Skipped and failed resources
  have no statements.
- "sarif": a SARIF 2.1.0 log with a result per finding, whose level follows the effective
  severity; a finding that was rescored to need no attention is suppressed. Skipped and
  failed resources are notifications of the run.

What a format has no member for (effective severity, due date, scope of the rescoring,
platforms, triage policy) is written as properties named "ocm.software:odg:<name>", in
OpenVEX as text in the status notes. Findings that are no vulnerabilities have a place only
in SARIF and, for licences, in CycloneDX.

The command fails when a resource could not be scanned, and with --fail-on when a finding
is at or above the given severity after rescoring, whatever the output format.`,
			compref.DefaultPrefix,
			strings.Join([]string{ociv1.Type, ctfv1.Type}, "|"),
			strings.Join([]string{ociv1.ShortType, ociv1.ShortType2, ctfv1.ShortType, ctfv1.ShortType2}, "|"),
			trivy.Name, grype.Name, license.Name,
		),
		Example: strings.TrimSpace(`
Scanning every resource of a component version with a local trivy:

scan component-version ghcr.io/open-component-model//ocm.software/cli:0.17.0
scan cv ./path/to/ctf//ocm.software/cli:0.17.0 -o json

Scanning one resource, and failing on effective findings of severity HIGH or worse:

scan cv ghcr.io/open-component-model//ocm.software/cli:0.17.0 --identity name=image --fail-on HIGH

Scanning referenced component versions as well, applying rescorings:

scan cv ghcr.io/open-component-model//ocm.software/cli:0.17.0 --recursive --rescorings rescorings.yaml

Listing the licences of the packages in the resources:

scan cv ghcr.io/open-component-model//ocm.software/cli:0.17.0 --scanner license

Writing what was found and decided as documents other tools read, and applying a VEX
document of the supplier of an image:

scan cv ghcr.io/open-component-model//ocm.software/cli:0.17.0 -o cyclonedx > cli.cdx.json
scan cv ghcr.io/open-component-model//ocm.software/cli:0.17.0 -o sarif > cli.sarif
scan cv ghcr.io/open-component-model//ocm.software/cli:0.17.0 --rescorings supplier.openvex.json --rescoring-scope single -o openvex
`),
		RunE:              ScanComponentVersion,
		DisableAutoGenTag: true,
	}

	cmd.Flags().StringArray(FlagIdentity, nil, "identity of a resource to scan, for example \"name=image,architecture=amd64\"; "+
		"can be given more than once. Without it every resource is scanned")
	cmd.Flags().StringArray(FlagType, nil, "scan only resources of this type; can be given more than once. "+
		"Without it the resources of the types the scanner supports are scanned")
	cmd.Flags().Bool(FlagRecursive, false, "also scan the component versions referenced, directly or indirectly")
	cmd.Flags().String(FlagScanner, trivy.Name, "name of the scanner: a scanner service of the scan configuration, "+
		"or one of the local scanners "+strings.Join(localScannerNames(), ", "))
	cmd.Flags().String(FlagSBOMFrom, trivy.Name, "name of the scanner that takes the inventory of content for a --scanner that only reads SBOMs. "+
		"Without the flag, the sbomFrom of the scanner in the scan configuration is used when it has one")
	enum.Var(cmd.Flags(), FlagMode, scanModes(), `what is scanned
  binary: the content of the resource
  sbom: the SBOMs attached to the resource; fails without an SBOM for every platform
  sbom_with_binary_fallback: the SBOMs attached to the resource when they cover every platform, else its content`)
	cmd.Flags().String(FlagRescorings, "", "file with rescorings to apply: rescorings in YAML or JSON (a list, or an object with the member \"rescorings\"), "+
		"or a VEX document (OpenVEX, or CycloneDX with analyses)")
	enum.Var(cmd.Flags(), FlagRescoringScope, rescoringScopes(), `how far a rescoring reaches that is read from a VEX document
  artefact: every version of the resource
  single: this version of the resource
  component: every resource of the component
  global: every resource`)
	cmd.Flags().Bool(FlagSkipDBUpdate, false, "do not download or update the vulnerability database of a local scanner; "+
		"fails when there is none. A local trivy then scans with the database that is there whatever its age, "+
		"where it otherwise replaces one that is older than the dbMaxAge of its configuration (120h)")
	cmd.Flags().Bool(FlagJavaDB, false, "local trivy only: also download the Java index database (about 1 GiB), "+
		"which scanning Java archives needs")
	cmd.Flags().Int(FlagConcurrency, DefaultConcurrency, "number of resources scanned at the same time")
	enum.VarP(cmd.Flags(), FlagOutput, "o", outputFormats(), `output format of the findings
  table, json, yaml: the findings as the command has them
  cyclonedx: a CycloneDX 1.6 BOM with vulnerabilities and their analysis (VEX)
  openvex: an OpenVEX 0.2.0 document
  sarif: a SARIF 2.1.0 log`)
	cmd.Flags().String(FlagFailOn, "", "fail when a finding is at or above this severity after rescoring: "+
		"the id of a categorisation of the triage policy, for example HIGH. A finding is compared with the value "+
		"the categorisation has for findings of its own type; where its type has no categorisation of that id, "+
		"with the value of the first finding type of the policy that has one")

	return cmd
}

// scanModes returns the scan modes, the default first.
func scanModes() []string {
	all := []string{string(scan.DefaultMode)}
	for _, mode := range []scan.Mode{scan.ModeBinary, scan.ModeSBOM, scan.ModeSBOMWithBinaryFallback} {
		if mode != scan.DefaultMode {
			all = append(all, string(mode))
		}
	}
	return all
}

// rescoringScopes returns the scopes a rescoring read from a VEX document can be given,
// the default first: a statement about an artifact is about the resource it is, in
// every version of it.
func rescoringScopes() []string {
	return []string{string(triage.ScopeArtefact), string(triage.ScopeSingle), string(triage.ScopeComponent), string(triage.ScopeGlobal)}
}

// options are the flags of the command.
type options struct {
	identities     []runtime.Identity
	types          []string
	recursive      bool
	scanner        string
	sbomFrom       string
	mode           scan.Mode
	rescorings     string
	rescoringScope triage.Scope
	// rescoringScopeGiven says that the scope was asked for, not defaulted.
	rescoringScopeGiven bool
	skipDBUpdate        bool
	javaDB              bool
	concurrency         int
	output              string
	failOn              string
}

func optionsFromFlags(cmd *cobra.Command) (options, error) {
	var (
		o    options
		errs []error
	)
	keep := func(err error, flag string) {
		if err != nil {
			errs = append(errs, fmt.Errorf("getting %s flag failed: %w", flag, err))
		}
	}
	var (
		identities     []string
		mode           string
		rescoringScope string
		err            error
	)
	identities, err = cmd.Flags().GetStringArray(FlagIdentity)
	keep(err, FlagIdentity)
	o.types, err = cmd.Flags().GetStringArray(FlagType)
	keep(err, FlagType)
	o.recursive, err = cmd.Flags().GetBool(FlagRecursive)
	keep(err, FlagRecursive)
	o.scanner, err = cmd.Flags().GetString(FlagScanner)
	keep(err, FlagScanner)
	o.sbomFrom, err = cmd.Flags().GetString(FlagSBOMFrom)
	keep(err, FlagSBOMFrom)
	mode, err = enum.Get(cmd.Flags(), FlagMode)
	keep(err, FlagMode)
	o.rescorings, err = cmd.Flags().GetString(FlagRescorings)
	keep(err, FlagRescorings)
	rescoringScope, err = enum.Get(cmd.Flags(), FlagRescoringScope)
	keep(err, FlagRescoringScope)
	o.rescoringScope, o.rescoringScopeGiven = triage.Scope(rescoringScope), cmd.Flags().Changed(FlagRescoringScope)
	o.skipDBUpdate, err = cmd.Flags().GetBool(FlagSkipDBUpdate)
	keep(err, FlagSkipDBUpdate)
	o.javaDB, err = cmd.Flags().GetBool(FlagJavaDB)
	keep(err, FlagJavaDB)
	o.concurrency, err = cmd.Flags().GetInt(FlagConcurrency)
	keep(err, FlagConcurrency)
	o.output, err = enum.Get(cmd.Flags(), FlagOutput)
	keep(err, FlagOutput)
	o.failOn, err = cmd.Flags().GetString(FlagFailOn)
	keep(err, FlagFailOn)
	if err := errors.Join(errs...); err != nil {
		return options{}, err
	}

	if o.mode, err = scan.ParseMode(mode); err != nil {
		return options{}, fmt.Errorf("invalid --%s: %w", FlagMode, err)
	}
	if o.concurrency < 1 {
		return options{}, fmt.Errorf("invalid --%s %d: must be at least 1", FlagConcurrency, o.concurrency)
	}
	if o.scanner == "" {
		return options{}, fmt.Errorf("invalid --%s: a scanner name is required", FlagScanner)
	}
	for _, value := range identities {
		identity, err := runtime.ParseIdentity(value)
		if err != nil {
			return options{}, fmt.Errorf("parsing resource identity %q failed: %w", value, err)
		}
		if len(identity) == 0 {
			return options{}, fmt.Errorf("invalid --%s %q: an identity has at least one attribute", FlagIdentity, value)
		}
		o.identities = append(o.identities, identity)
	}
	return o, nil
}

func ScanComponentVersion(cmd *cobra.Command, args []string) error {
	pluginManager, credentialGraph, _, err := shared.GetContextItems(cmd)
	if err != nil {
		return err
	}
	// Resources are scanned side by side, and so are the bindings that log through the
	// default logger: one handler for all of it keeps the lines of the log apart.
	logger := slog.Default()
	opts, err := optionsFromFlags(cmd)
	if err != nil {
		return err
	}
	ctx := cmd.Context()
	ocmContext := ocmctx.FromContext(ctx)
	config := ocmContext.Configuration()

	// Everything that can be wrong without a scanner is checked before one is set up:
	// that may download a database.
	triageConfig, err := triagev1alpha1.LookupConfig(config)
	if err != nil {
		return fmt.Errorf("could not get triage configuration: %w", err)
	}
	policy, err := triageConfig.Policy()
	if err != nil {
		return fmt.Errorf("could not build the triage policy: %w", err)
	}
	threshold, err := resolveFailOnThreshold(policy, opts.failOn)
	if err != nil {
		return err
	}
	rescorings, fromVEX, err := loadAndValidateRescorings(logger, opts, policy)
	if err != nil {
		return err
	}

	components, err := resolveComponentVersions(ctx, pluginManager, credentialGraph, config, args[0], opts.recursive)
	if err != nil {
		return err
	}
	selected, err := selectResourcesByIdentity(components, opts.identities)
	if err != nil {
		return err
	}

	setup := scannerSetup{
		config:       config,
		logger:       logger,
		skipDBUpdate: opts.skipDBUpdate,
		javaDB:       opts.javaDB,
	}
	if filesystemConfig := ocmContext.FilesystemConfig(); filesystemConfig != nil && filesystemConfig.TempFolder != nil {
		setup.tempDir = *filesystemConfig.TempFolder
	}
	scanner, capabilities, err := setup.setUpScanner(ctx, opts.scanner)
	if err != nil {
		return err
	}
	for _, findingType := range capabilities.FindingTypes {
		if _, ok := policy.Config(findingType); !ok {
			// Nothing of that type would be shown, and nothing would say why.
			logger.Warn("the triage policy has no configuration for a finding type of the scanner: its findings of that type are not reported; "+
				"add one to a triage.config.ocm.software entry of the OCM configuration",
				slog.String("scanner", capabilities.Name), slog.String("finding_type", string(findingType)))
		}
	}

	run := &scanRun{
		logger:       logger,
		scanner:      scanner,
		capabilities: capabilities,
		mode:         opts.mode,
		policy:       policy,
		rescorings:   rescorings,
		vex:          fromVEX,
		// There is no history in a local run: what is found is discovered today.
		discoveredAt: time.Now().UTC().Truncate(24 * time.Hour),
		source: func(component *componentVersion) scan.Source {
			return &source{
				pluginManager:   pluginManager,
				credentialGraph: credentialGraph,
				logger:          logger,
				component:       component,
			}
		},
	}
	// A scanner that only reads SBOMs needs one that takes the inventory of content,
	// unless content is never scanned.
	if capabilities.SBOMOnly() && opts.mode != scan.ModeSBOM {
		sbomFrom := opts.sbomFrom
		if configured := setup.configuredSBOMFrom(opts.scanner); configured != "" && !cmd.Flags().Changed(FlagSBOMFrom) {
			// What the scan configuration says about the scanner is the better default.
			sbomFrom = configured
		}
		if run.sbomFrom, run.sbomFromCapabilities, err = setup.setUpScanner(ctx, sbomFrom); err != nil {
			return fmt.Errorf("--%s: %w", FlagSBOMFrom, err)
		}
	}

	selected = run.selectResourcesByType(selected, opts.types)
	if len(selected) == 0 {
		logger.Warn("no resource to scan", slog.String("scanner", capabilities.Name))
	}

	results := make([]exchange.Result, len(selected))
	group, groupCtx := errgroup.WithContext(ctx)
	group.SetLimit(opts.concurrency)
	for i := range selected {
		group.Go(func() error {
			results[i] = run.scanAndAssessResource(groupCtx, selected[i])
			return nil
		})
	}
	// No scan returns an error: what goes wrong with a resource is its result.
	_ = group.Wait()
	if err := ctx.Err(); err != nil {
		return err
	}

	documentOptions := exchange.Options{
		TriagePolicy: policy.Hash,
		Timestamp:    time.Now().UTC().Truncate(time.Second),
		// The component version the reference names: the others are here because it
		// refers to them.
		ComponentName:    components[0].descriptor.Component.Name,
		ComponentVersion: components[0].descriptor.Component.Version,
	}
	if err := writeResults(cmd.OutOrStdout(), logger, opts.output, capabilities, policy, results, documentOptions); err != nil {
		return err
	}
	return logSummaryAndReturnExitError(logger, results, threshold)
}

// loadAndValidateRescorings reads the rescorings file, if one is given: rescorings as
// they are, or a VEX document whose statements become rescorings per resource. Both are
// checked against the policy before anything is scanned: a rescoring to a severity the
// policy does not have for its finding type could only fail every resource it applies
// to.
func loadAndValidateRescorings(logger *slog.Logger, opts options, policy triage.Policy) ([]triage.Rescoring, *vexRescorings, error) {
	path := opts.rescorings
	if path == "" {
		if opts.rescoringScopeGiven {
			return nil, nil, fmt.Errorf("--%s is the scope of the rescorings read from a VEX document: give one with --%s", FlagRescoringScope, FlagRescorings)
		}
		return nil, nil, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, fmt.Errorf("opening the rescorings file failed: %w", err)
	}

	document, err := vex.Read(bytes.NewReader(data))
	switch {
	case err == nil:
		// Nothing is converted without findings; what the policy lacks, and what of the
		// document cannot be read, shows all the same.
		_, skipped, err := document.RescoringsFor(nil, vex.Conversion{Policy: policy})
		if err != nil {
			return nil, nil, fmt.Errorf("the VEX document %q cannot be applied: %w", path, err)
		}
		for _, statement := range skipped {
			logger.Warn("a statement of the VEX document cannot be applied as it is written",
				slog.Int("statement", statement.Statement), slog.String("vulnerability", statement.Vulnerability), slog.String("reason", statement.Reason))
		}
		return nil, &vexRescorings{document: document, scope: opts.rescoringScope}, nil
	case !errors.Is(err, vex.ErrNotVEX):
		return nil, nil, fmt.Errorf("reading the VEX document %q failed: %w", path, err)
	case opts.rescoringScopeGiven:
		return nil, nil, fmt.Errorf("--%s is the scope of the rescorings read from a VEX document; %q is a rescorings file, whose entries name their scope",
			FlagRescoringScope, path)
	}

	rescorings, err := triage.LoadRescorings(bytes.NewReader(data))
	if err != nil {
		return nil, nil, fmt.Errorf("reading the rescorings file %q failed: %w", path, err)
	}
	for i := range rescorings {
		rescoring := &rescorings[i]
		// A rescoring of a finding type the policy does not configure never applies.
		cfg, ok := policy.Config(rescoring.FindingType)
		if !ok {
			continue
		}
		entry := fmt.Sprintf("entry %d", i+1)
		if rescoring.ID != "" {
			entry += fmt.Sprintf(" (id %q)", rescoring.ID)
		}
		categorisation, ok := cfg.CategorisationByID(rescoring.Severity)
		if !ok {
			return nil, nil, fmt.Errorf("invalid rescorings file %q: %s has the severity %q, which is not a categorisation of %s in the triage policy; valid are %s",
				path, entry, rescoring.Severity, rescoring.FindingType, strings.Join(categorisationIDs(cfg), ", "))
		}
		if rescoring.Justification != "" && categorisation.Value != 0 {
			// A justification says why a finding does not count: with one that
			// still counts, the rescoring would say two things.
			return nil, nil, fmt.Errorf("invalid rescorings file %q: %s has the justification %q and the severity %q: a justification says why a finding "+
				"does not affect the resource, and belongs to a rescoring to a severity of value 0",
				path, entry, rescoring.Justification, rescoring.Severity)
		}
	}
	return rescorings, nil, nil
}

// resolveFailOnThreshold returns the severity from which on findings fail the command, nil
// without id. The id must be a categorisation of at least one finding type of the
// policy.
func resolveFailOnThreshold(policy triage.Policy, id string) (*failOn, error) {
	if id == "" {
		return nil, nil
	}
	threshold := &failOn{values: make(map[scan.FindingType]int, len(policy.Findings))}
	var known []string
	for i := range policy.Findings {
		cfg := &policy.Findings[i]
		categorisation, ok := cfg.CategorisationByID(id)
		if !ok {
			known = append(known, fmt.Sprintf("%s: %s", cfg.Type, strings.Join(categorisationIDs(cfg), ", ")))
			continue
		}
		if len(threshold.values) == 0 {
			threshold.id, threshold.fallback = categorisation.ID, categorisation.Value
		}
		threshold.values[cfg.Type] = categorisation.Value
	}
	if len(threshold.values) == 0 {
		return nil, fmt.Errorf("invalid --%s %q: not a categorisation of the triage policy; valid are %s", FlagFailOn, id, strings.Join(known, "; "))
	}
	return threshold, nil
}

func categorisationIDs(cfg *triage.FindingConfig) []string {
	ids := make([]string, len(cfg.Categorisations))
	for i := range cfg.Categorisations {
		ids[i] = cfg.Categorisations[i].ID
	}
	return ids
}

// failOn is the severity from which on findings fail the command.
type failOn struct {
	// id is the id of the categorisation.
	id string
	// values has the value of that categorisation for every finding type that has it.
	values map[scan.FindingType]int
	// fallback is the value of the first finding type of the policy that has it: what
	// findings of a type without such a categorisation are compared with.
	fallback int
}

// isReachedBy reports whether a finding is at or above the severity.
func (f *failOn) isReachedBy(finding *exchange.Finding) bool {
	value, ok := f.values[finding.Observation.Type]
	if !ok {
		value = f.fallback
	}
	return finding.Assessment.EffectiveValue >= value
}

// logSummaryAndReturnExitError returns the error the command ends with, nil when every resource was scanned
// and no finding reaches the threshold.
func logSummaryAndReturnExitError(logger *slog.Logger, results []exchange.Result, threshold *failOn) error {
	var failed, skipped, findings int
	atOrAbove := false
	for i := range results {
		switch results[i].Status {
		case exchange.StatusFailed:
			failed++
		case exchange.StatusSkipped:
			skipped++
		}
		findings += len(results[i].Findings)
		for j := range results[i].Findings {
			if threshold != nil && threshold.isReachedBy(&results[i].Findings[j]) {
				atOrAbove = true
			}
		}
	}
	logger.Info("scan finished",
		slog.Int("resources", len(results)),
		slog.Int("succeeded", len(results)-failed-skipped),
		slog.Int("skipped", skipped),
		slog.Int("failed", failed),
		slog.Int("findings", findings))

	switch {
	case failed > 0:
		return fmt.Errorf("%d resource(s) failed to scan", failed)
	case atOrAbove:
		return fmt.Errorf("findings at or above %s found", threshold.id)
	default:
		return nil
	}
}
