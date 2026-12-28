package component_version

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"

	"github.com/spf13/cobra"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"sigs.k8s.io/yaml"

	"ocm.software/open-component-model/bindings/go/cli/cmd/configuration"
	ocmctx "ocm.software/open-component-model/bindings/go/cli/internal/context"
	"ocm.software/open-component-model/bindings/go/cli/internal/flags/enum"
	"ocm.software/open-component-model/bindings/go/cli/internal/render"
	"ocm.software/open-component-model/bindings/go/cli/internal/render/progress"
	"ocm.software/open-component-model/bindings/go/cli/internal/render/progress/bar"
	"ocm.software/open-component-model/bindings/go/cli/internal/repository/ocm"
	genericv1 "ocm.software/open-component-model/bindings/go/configuration/generic/v1/spec"
	versioningspec "ocm.software/open-component-model/bindings/go/configuration/versioning/v1alpha1/spec"
	"ocm.software/open-component-model/bindings/go/credentials"
	httpv1alpha1 "ocm.software/open-component-model/bindings/go/http/spec/config/v1alpha1"
	"ocm.software/open-component-model/bindings/go/internal/telemetry"
	"ocm.software/open-component-model/bindings/go/oci/compref"
	ctfv1 "ocm.software/open-component-model/bindings/go/oci/spec/repository/v1/ctf"
	"ocm.software/open-component-model/bindings/go/plugin/manager"
	"ocm.software/open-component-model/bindings/go/repository/component/resolvers"
	"ocm.software/open-component-model/bindings/go/runtime"
	"ocm.software/open-component-model/bindings/go/runtime/versioning"
	"ocm.software/open-component-model/bindings/go/transfer"
	transferv1alpha1 "ocm.software/open-component-model/bindings/go/transfer/v1alpha1/spec"
	graphPkg "ocm.software/open-component-model/bindings/go/transform/graph"
	graphBuilder "ocm.software/open-component-model/bindings/go/transform/graph/builder"
	graphRuntime "ocm.software/open-component-model/bindings/go/transform/graph/runtime"
	transformv1alpha1 "ocm.software/open-component-model/bindings/go/transform/spec/v1alpha1"
)

const (
	FlagDryRun       = "dry-run"
	FlagOutput       = "output"
	FlagRecursive    = "recursive"
	FlagTransferSpec = "transfer-spec"
	FlagConstraint   = "constraint"
	FlagLatest       = "latest"
	FlagConcurrency  = "concurrency-limit"

	// Each node emits 2 events (Running + Completed/Failed) and since the tracker consumes
	// them faster than the transfer produces, 16 is enough to avoid blocking with room to grow.
	eventBufferSize = 16
)

// Tracing of the command. The root span covers the whole transfer: resolving
// the component versions, building the graph and running it. Each phase of the
// command is a child span of the root span.
const (
	ScopeName    = "ocm.software/open-component-model/bindings/go/cli/cmd/transfer/component-version"
	SpanTransfer = "Transfer.ComponentVersion"

	SpanLoadSpec                 = "Transfer.LoadSpec"
	SpanResolveComponentVersions = "Transfer.ResolveComponentVersions"
	SpanBuildGraph               = "Transfer.BuildGraph"
	SpanProcessGraph             = "Transfer.ProcessGraph"

	AttrSource = "ocm.transfer.source"
	AttrTarget = "ocm.transfer.target"
	AttrNodes  = "ocm.transfer.graph.nodes"
)

func New() *cobra.Command {
	cmd := &cobra.Command{
		Use:        "component-version {reference} {target}",
		Aliases:    []string{"cv", "component-versions", "cvs", "componentversion", "componentversions", "component", "components", "comp", "comps", "c"},
		SuggestFor: []string{"version", "versions"},
		Short:      "Transfer one or more component versions between OCM repositories",
		Long: `Transfer component version(s) from a source repository to
a target repository using an internally generated transformation graph.

When a version is included in the source reference, exactly that version is transferred.
A digest pins it (see "ocm get cv --help"). With an OCI digest, "@sha256:<hex>", the descriptor and all
local resources are read from the source artifact with that digest instead of through the version tag,
and the version may be omitted. With a normalized digest, "@jsonNormalisation.v4alpha3+sha256:<hex>"
(the digest signatures sign), the transfer fails unless the source descriptor matches it. An OCI digest
is specific to the source repository; a normalized digest also matches the transferred copy.
When the version is omitted (and no OCI digest is given), all versions of the component are discovered and transferred.
When the source is a repository reference (without a component), every component version
the repository contains is transferred (component listing is currently CTF-only).
Use --constraint to restrict which versions are selected, and --latest to transfer
only the newest matching version. Both apply per component.

OCI, CTF, and Helm repositories are supported as transfer sources.
OCI and CTF repositories are supported as transfer targets, while Helm repositories are not supported.

By default, local blobs are copied and all other resources stay by reference (their access
is unchanged in the target). Uploader configurations in the OCM configuration decide
what happens to a resource: oci.uploader.transfer.config.ocm.software/v1alpha1 (separate OCI
artifacts), http.uploader.transfer.config.ocm.software/v1alpha1 (custom HTTP targets),
git.uploader.transfer.config.ocm.software/v1alpha1 (push Git history into an existing Git repository),
localblob.uploader.transfer.config.ocm.software/v1alpha1 (copy as local blobs) and
reference.uploader.transfer.config.ocm.software/v1alpha1 (keep by reference). Each selects
resources with a CEL match expression over resource and target (test access types with
resource.access.isType("OCIImage"), which resolves aliases and versions); the first uploader
whose match is true handles the resource. The deprecated --copy-resources and --upload-as flags
still work: they are translated into uploader entries appended after the configured ones (see
the "Migrate from --upload-as to Uploader Configurations" guide on ocm.software). --recursive walks the
component's references and transfers them too.

Driving defaults from the OCM configuration:
  A transfer.config.ocm.software/v1alpha1 entry inside the central OCM configuration
  (passed via --config) sets defaults for --recursive. Its unmatchedResourcePolicy (Ignore, Warn,
  Fail; default Warn) decides whether a resource no uploader selects is silently given the
  baseline, logged as a warning, or fails the transfer.
  Explicit command-line flags always override the values from the configuration.

Two-step workflow (generate, review, replay):
  --dry-run builds and validates the graph without executing it, and with -o yaml|json prints
  the resulting TransformationGraphDefinition. --transfer-spec then replays a saved definition
  from a file (or stdin with "-"):
    1. Generate the spec:  transfer cv --dry-run -o yaml -r {reference} {target} > spec.yaml
    2. Review/edit spec.yaml, then execute: transfer cv --transfer-spec spec.yaml
  All graph-shaping flags (--recursive, --copy-resources, --upload-as) and any transfer or uploader
  configuration entry are baked into the spec during step 1 and are therefore ignored in
  step 2 - the spec is the full graph definition. Only --dry-run, --output, and
  --concurrency-limit remain meaningful when replaying a spec.

How the graph is built:
  Internally the command assembles a TransformationGraphDefinition from these node types,
  selected based on the source/target references:
    1. CTFGetComponentVersion -> OCIGetComponentVersion
    2. CTFAddComponentVersion -> OCIAddComponentVersion
    3. Transfer{OCI,CTF}LocalBlobTo{OCI,CTF}LocalBlob (local blobs, streamed)
    4. TransferOCIArtifactTo{OCI,CTF}LocalBlob (local blob uploader), or TransferOCIArtifact (OCI uploader)
    5. GetHelmChart -> OCIAddLocalResource (http(s):// Helm charts, copied as tgz; oci:// charts are copied as OCI artifacts, see 4)
    6. DownloadWgetResource / DownloadS3Resource -> OCIAddLocalResource
    7. GetGitResource -> OCIAddLocalResource, or GetGitResource / OCIGetLocalResource -> AddGitResource (Git uploader)`,
		Example: strings.TrimSpace(`
# Transfer a component version from a CTF archive to an OCI registry
transfer component-version ctf::./my-archive//ocm.software/mycomponent:1.0.0 ghcr.io/my-org/ocm

# Transfer from one OCI registry to another
transfer component-version ghcr.io/source-org/ocm//ocm.software/mycomponent:1.0.0 ghcr.io/target-org/ocm

# Transfer all versions of a component (omit version from reference)
transfer component-version ctf::./my-archive//ocm.software/mycomponent ghcr.io/my-org/ocm

# Transfer every component version contained in a CTF archive (repository reference as source)
transfer component-version ./my-archive ghcr.io/my-org/ocm
transfer component-version ctf::./my-archive ghcr.io/my-org/ocm

# Transfer all versions matching a version constraint
transfer component-version ctf::./my-archive//ocm.software/mycomponent ghcr.io/my-org/ocm --constraint ">= 1.0.0, < 2.0.0"

# Transfer only the latest version
transfer component-version ctf::./my-archive//ocm.software/mycomponent ghcr.io/my-org/ocm --latest

# Upload OCI images, oci:// Helm charts and OCI-manifest local blobs as separate OCI artifacts and copy
# every other resource as a local blob. With ./.ocmconfig in the working directory (merged with
# your other OCM configuration files) containing:
#   type: generic.config.ocm.software/v1
#   configurations:
#   - type: oci.uploader.transfer.config.ocm.software/v1alpha1
#   - type: localblob.uploader.transfer.config.ocm.software/v1alpha1
transfer component-version ghcr.io/source-org/ocm//ocm.software/mycomponent:1.0.0 ghcr.io/target-org/ocm

# Keep one resource by reference and copy all others as local blobs. With ./.ocmconfig containing:
#   type: generic.config.ocm.software/v1
#   configurations:
#   - type: reference.uploader.transfer.config.ocm.software/v1alpha1
#     match: resource.name == "base-os-image"
#   - type: localblob.uploader.transfer.config.ocm.software/v1alpha1
transfer component-version ghcr.io/source-org/ocm//ocm.software/mycomponent:1.0.0 ghcr.io/target-org/ocm

# Drive defaults from the OCM configuration. With --config ./ocmconfig.yaml containing:
#   type: generic.config.ocm.software/v1
#   configurations:
#   - type: transfer.config.ocm.software/v1alpha1
#     recursive: -1
#   - type: localblob.uploader.transfer.config.ocm.software/v1alpha1
# the following invocation transfers recursively with all resources copied.
# Any explicit flag still overrides the corresponding configuration value.
transfer component-version --config ./ocmconfig.yaml ghcr.io/source-org/ocm//ocm.software/mycomponent:1.0.0 ghcr.io/target-org/ocm

# Two-step transfer: generate a spec with all desired flags, then review and execute
transfer component-version --dry-run -o yaml -r ghcr.io/source-org/ocm//ocm.software/mycomponent:1.0.0 ghcr.io/target-org/ocm > spec.yaml
# (review/edit spec.yaml as needed, e.g. change the target registry)
transfer component-version --transfer-spec spec.yaml
`),
		Args:              transferArgs,
		RunE:              TransferComponentVersion,
		DisableAutoGenTag: true,
	}

	enum.VarP(cmd.Flags(), FlagOutput, "o", []string{render.OutputFormatYAML.String(), render.OutputFormatJSON.String(), render.OutputFormatNDJSON.String()}, "output format of the component descriptors")
	cmd.Flags().Bool(FlagDryRun, false, "build and validate the graph but do not execute")
	cmd.Flags().BoolP(FlagRecursive, "r", false, "recursively discover and transfer component versions")
	registerLegacyFlags(cmd.Flags())
	cmd.Flags().String(FlagTransferSpec, "", "path to a transfer specification file (use \"-\" for stdin). The input must hold exactly one transfer spec document; OCM configuration documents in the same stdin stream are rejected unless --config - is also given")
	cmd.Flags().String(FlagConstraint, "", "version constraint evaluated by each version's configured scheme; versions with no applicable scheme are retained (e.g. \">= 1.0.0, < 2.0.0\"); only used when no version is specified in the reference")
	cmd.Flags().Bool(FlagLatest, false, "if set, only the latest version of the component is transferred; only used when no version is specified in the reference")
	cmd.Flags().Int(FlagConcurrency, 4, "maximum number of transformation nodes processed in parallel; independent nodes run concurrently while dependency ordering is preserved. Increase it to speed up large graphs, decrease it to reduce load on the registry")

	return cmd
}

// startTransferSpan starts the root span of the transfer and puts its context
// into cmd, so the spans of the resolution and of the graph nodes are below it.
func startTransferSpan(cmd *cobra.Command, args []string) (context.Context, trace.Span) {
	var attrs []attribute.KeyValue
	if len(args) == 2 {
		attrs = append(attrs,
			attribute.String(AttrSource, telemetry.RedactReference(args[0])),
			attribute.String(AttrTarget, telemetry.RedactReference(args[1])),
		)
	}
	ctx, span := otel.Tracer(ScopeName).Start(cmd.Context(), SpanTransfer, trace.WithAttributes(attrs...)) //nolint:spancheck // the caller ends the span
	cmd.SetContext(ctx)
	return ctx, span //nolint:spancheck // see above
}

func transferArgs(cmd *cobra.Command, args []string) error {
	specPath, err := cmd.Flags().GetString(FlagTransferSpec)
	if err != nil {
		return fmt.Errorf("getting transfer-spec flag failed: %w", err)
	}

	if specPath != "" {
		if len(args) > 0 {
			return fmt.Errorf("positional arguments are not allowed when --%s is set", FlagTransferSpec)
		}
		ignoredFlags := []string{FlagRecursive, FlagCopyResources, FlagUploadAs}
		for _, name := range ignoredFlags {
			if cmd.Flags().Changed(name) {
				slog.Warn(fmt.Sprintf("--%s has no effect when --%s is set", name, FlagTransferSpec))
			}
		}
		return nil
	}
	return cobra.ExactArgs(2)(cmd, args)
}

func TransferComponentVersion(cmd *cobra.Command, args []string) (err error) {
	ctx, span := startTransferSpan(cmd, args)
	defer func() {
		telemetry.FailSpan(span, err, args...)
		span.End()
	}()

	dryRun, err := cmd.Flags().GetBool(FlagDryRun)
	if err != nil {
		return fmt.Errorf("getting dry-run flag failed: %w", err)
	}

	output, err := enum.Get(cmd.Flags(), FlagOutput)
	if err != nil {
		return fmt.Errorf("getting output flag failed: %w", err)
	}

	concurrency, err := cmd.Flags().GetInt(FlagConcurrency)
	if err != nil {
		return fmt.Errorf("getting concurrency-limit flag failed: %w", err)
	}

	octx := ocmctx.FromContext(ctx)

	pm := octx.PluginManager()
	if pm == nil {
		return fmt.Errorf("plugin manager missing in context")
	}

	credGraph := octx.CredentialGraph()
	if credGraph == nil {
		return fmt.Errorf("credentials graph not found in context")
	}

	httpConfig, err := httpv1alpha1.ResolveHTTPConfig(octx.Configuration())
	if err != nil {
		return fmt.Errorf("could not get http configuration: %w", err)
	}

	specPath, err := cmd.Flags().GetString(FlagTransferSpec)
	if err != nil {
		return fmt.Errorf("getting transfer-spec flag failed: %w", err)
	}

	// Progress goes to stderr so dry-run spec output on stdout remains clean for piping.
	tracker := progress.NewTracker(ctx, cmd.ErrOrStderr(), bar.NewVisualizer[*graphPkg.Transformation])
	defer tracker.Stop()

	var tgd *transformv1alpha1.TransformationGraphDefinition

	if specPath != "" {
		op := tracker.StartOperation("Loading transfer spec")
		tgd, err = loadTransferSpec(ctx, specPath, cmd.InOrStdin())
		op.Finish(err)
		if err != nil {
			return err
		}
	} else {
		opName := "Resolving component versions"
		if dryRun {
			opName += " (dry run)"
		}
		// Graph construction discovers component references recursively, so the number
		// of resolutions is not known up front: track them as an indeterminate log
		// instead of a progress bar.
		resolutionEvents := make(chan resolutionEvent, eventBufferSize)
		op := tracker.StartOperation(opName,
			progress.WithEvents(resolutionEvents, mapResolutionEvent, progress.IndeterminateTotal))
		tgd, err = buildGraphDefinitionFromArgs(cmd, args, octx, pm, credGraph, resolutionEvents)
		close(resolutionEvents)
		op.Finish(err)
		if err != nil {
			return err
		}
	}

	// Build transformation graph
	b := transfer.NewDefaultBuilder(
		pm.ComponentVersionRepositoryRegistry,
		pm.ResourcePluginRegistry,
		credGraph,
		transfer.WithHTTPConfig(httpConfig),
		transfer.WithTempDir(tempFolder(octx)),
	)
	// BuildAndCheck wires and checks every transformation node; the node count
	// is known from the TGD, so track it as a determinate operation.
	buildEvents := make(chan graphRuntime.ProgressEvent, eventBufferSize)
	buildOp := tracker.StartOperation("Building transformation graph",
		progress.WithEvents(buildEvents, mapEvent, len(tgd.Transformations)),
		progress.WithErrorFormatter(formatError))
	graph, err := buildGraph(ctx, b.
		WithConcurrency(concurrency).
		WithEvents(make(chan graphRuntime.ProgressEvent, eventBufferSize)).
		WithBuildEvents(buildEvents), tgd)
	buildOp.Finish(err)
	if err != nil {
		reader, rerr := renderTGD(tgd, output)
		if rerr != nil {
			return errors.Join(err, rerr)
		}
		defer func() {
			if reader != nil {
				_ = reader.Close()
			}
		}()
		raw, readErr := io.ReadAll(reader)
		if readErr != nil {
			return errors.Join(err, readErr)
		}
		if len(raw) == 0 {
			return err
		}
		return errors.Join(err, fmt.Errorf("%s", raw))
	}

	if dryRun {
		reader, err := renderTGD(tgd, output)
		if err != nil {
			return fmt.Errorf("rendering transformation graph failed: %w", err)
		}
		defer func() {
			if err := reader.Close(); err != nil {
				slog.WarnContext(ctx, "closing transformation graph reader failed", "error", err)
			}
		}()
		if _, err := io.Copy(cmd.OutOrStdout(), reader); err != nil {
			return fmt.Errorf("writing transformation graph failed: %w", err)
		}
		return nil
	}

	// Execute graph with progress tracking
	op := tracker.StartOperation("Transferring component versions",
		progress.WithEvents(graph.Events(), mapEvent, graph.NodeCount()),
		progress.WithConcurrency[*graphPkg.Transformation](concurrency),
		progress.WithErrorFormatter(formatError))

	if err := processGraph(ctx, graph); err != nil {
		op.Finish(err)
		return fmt.Errorf("graph execution failed: %w", err)
	}
	op.Finish(nil)

	tracker.Stop() // Restore slog before the log below; defer is the safety net for error paths.
	slog.DebugContext(ctx, "transfer completed successfully")
	return nil
}

// buildGraph wires and checks every transformation node of tgd.
func buildGraph(ctx context.Context, b *graphBuilder.Builder, tgd *transformv1alpha1.TransformationGraphDefinition) (_ *graphBuilder.Graph, err error) {
	_, span := otel.Tracer(ScopeName).Start(ctx, SpanBuildGraph)
	defer span.End()
	defer func() { telemetry.FailSpan(span, err) }()
	return b.BuildAndCheck(tgd)
}

// processGraph runs the transformations of graph. The span of each node is a
// child of the span of this phase.
func processGraph(ctx context.Context, graph *graphBuilder.Graph) (err error) {
	ctx, span := otel.Tracer(ScopeName).Start(ctx, SpanProcessGraph, trace.WithAttributes(
		attribute.Int(AttrNodes, graph.NodeCount()),
	))
	defer span.End()
	defer func() { telemetry.FailSpan(span, err) }()
	return graph.Process(ctx)
}

// loadTransferSpec reads a TransformationGraphDefinition from a file path or stdin (when path is "-").
func loadTransferSpec(ctx context.Context, path string, stdin io.Reader) (_ *transformv1alpha1.TransformationGraphDefinition, err error) {
	_, span := otel.Tracer(ScopeName).Start(ctx, SpanLoadSpec)
	defer span.End()
	defer func() { telemetry.FailSpan(span, err) }()

	var data []byte

	if path == "-" {
		data, err = io.ReadAll(stdin)
		if err != nil {
			return nil, fmt.Errorf("reading transfer spec from stdin: %w", err)
		}
	} else {
		data, err = os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("reading transfer spec file %q: %w", path, err)
		}
	}

	spec, err := transferSpecDocument(data)
	if err != nil {
		return nil, fmt.Errorf("parsing transfer spec: %w", err)
	}

	tgd := &transformv1alpha1.TransformationGraphDefinition{}
	if err := yaml.Unmarshal(spec, tgd); err != nil {
		return nil, fmt.Errorf("parsing transfer spec: %w", err)
	}

	return tgd, nil
}

// transferSpecDocument returns the only document of a transfer spec. With --config -,
// OCM configuration is taken out of stdin before the command runs, so any configuration
// left here would silently not be applied. A plain yaml.Unmarshal would also silently
// take the first document and run an empty graph.
func transferSpecDocument(data []byte) ([]byte, error) {
	configs, specs, err := configuration.SplitConfigStream(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	if len(configs) > 0 {
		return nil, errors.New("OCM configuration is not allowed in a transfer spec, pass it with --config (use --config - for stdin)")
	}
	switch len(specs) {
	case 0:
		return nil, errors.New("no transfer spec document found")
	case 1:
		return specs[0], nil
	default:
		return nil, fmt.Errorf("expected exactly one transfer spec document, found %d", len(specs))
	}
}

func buildGraphDefinitionFromArgs(
	cmd *cobra.Command,
	args []string,
	octx *ocmctx.Context,
	pm *manager.PluginManager,
	credGraph credentials.Resolver,
	resolutionEvents chan<- resolutionEvent,
) (_ *transformv1alpha1.TransformationGraphDefinition, err error) {
	ctx, span := otel.Tracer(ScopeName).Start(cmd.Context(), SpanResolveComponentVersions)
	defer span.End()
	defer func() { telemetry.FailSpan(span, err, args...) }()
	cfg := octx.Configuration()

	if len(args) != 2 {
		return nil, fmt.Errorf("source component reference and target repository spec are required as positional arguments")
	}

	registry, err := versioningspec.RegistryFromConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("could not build versioning registry: %w", err)
	}

	fromSpec, repoProvider, sourceComponents, err := resolveSource(ctx, args[0], pm, credGraph, cfg, registry, resolutionEvents)
	if err != nil {
		return nil, err
	}

	toSpec, err := compref.ParseRepository(args[1],
		compref.WithCTFAccessMode(ctfv1.AccessModeReadWrite+"|"+ctfv1.AccessModeCreate),
	)
	if err != nil {
		return nil, fmt.Errorf("invalid target repository spec: %w", err)
	}

	transferCfg, err := transferv1alpha1.LookupConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("looking up transfer config failed: %w", err)
	}
	if transferCfg == nil {
		// LookupConfig returns nil when the central config has no transfer entry; start
		// from a zero value so the override branches below can write unconditionally.
		transferCfg = &transferv1alpha1.Config{}
	}

	uploaderSource, err := withLegacyFlagUploaders(cmd, cfg)
	if err != nil {
		return nil, err
	}
	uploaderCfgs, err := transferv1alpha1.LookupUploaderConfigs(uploaderSource)
	if err != nil {
		return nil, fmt.Errorf("looking up uploader configs failed: %w", err)
	}

	if cmd.Flags().Changed(FlagRecursive) {
		recursive, err := cmd.Flags().GetBool(FlagRecursive)
		if err != nil {
			return nil, fmt.Errorf("getting recursive flag failed: %w", err)
		}
		if recursive {
			transferCfg.Recursive = transferv1alpha1.RecursiveInfinite
		} else {
			transferCfg.Recursive = transferv1alpha1.RecursiveNone
		}
	}

	componentIDs, err := collectComponentIDs(ctx, cmd, registry, repoProvider, fromSpec, sourceComponents)
	if err != nil {
		return nil, err
	}

	tgd, err := transfer.BuildGraphDefinition(ctx, transferCfg, uploaderCfgs,
		transfer.Mapping{
			Components: componentIDs,
			Target:     toSpec,
			Resolver:   repoProvider,
		},
	)
	if err != nil {
		return nil, fmt.Errorf("building graph definition failed: %w", err)
	}

	return tgd, nil
}

// resolveSource parses the source as a component reference or, as a fallback, a
// repository reference. A repository reference transfers every component version it
// contains. The returned sourceComponents is nil for a component reference and holds
// the discovered component names otherwise.
func resolveSource(
	ctx context.Context,
	source string,
	pm *manager.PluginManager,
	credGraph credentials.Resolver,
	cfg *genericv1.Config,
	registry *versioning.Registry,
	resolutionEvents chan<- resolutionEvent,
) (fromSpec *compref.Ref, repoProvider resolvers.ComponentVersionRepositoryResolver, sourceComponents []string, err error) {
	parsed, err := ocm.ParseComponentOrRepository(ctx, source, registry)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("invalid source reference: %w", err)
	}
	sourceRepository := parsed.Repository()
	fromSpec = parsed.Component()

	resolverOpts := []ocm.RepositoryResolverOption{ocm.WithConfig(cfg)}
	if sourceRepository != nil {
		// Component names must be discovered before the resolver is built so they can
		// be registered as high-priority patterns for the source repository.
		if sourceComponents, err = listComponentsFromRepository(ctx, pm, sourceRepository); err != nil {
			return nil, nil, nil, fmt.Errorf("could not list components in source repository: %w", err)
		}
		if len(sourceComponents) == 0 {
			return nil, nil, nil, fmt.Errorf("no components found in source repository")
		}
		resolverOpts = append(resolverOpts, ocm.WithRepository(sourceRepository), ocm.WithComponentPatterns(sourceComponents))
	} else {
		resolverOpts = append(resolverOpts, ocm.WithComponentRef(fromSpec))
	}

	resolver, err := ocm.NewComponentRepositoryResolver(ctx, pm.ComponentVersionRepositoryRegistry, credGraph, resolverOpts...)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("could not initialize ocm repositoryProvider: %w", err)
	}

	return fromSpec, &resolutionProgressResolver{ComponentVersionRepositoryResolver: resolver, events: resolutionEvents}, sourceComponents, nil
}

// collectComponentIDs determines which component versions to transfer. For a
// component reference with an explicit version, exactly that version is used.
// Otherwise versions are listed and filtered (by --constraint and --latest) for the
// single referenced component, or for every component of a repository reference.
func collectComponentIDs(
	ctx context.Context,
	cmd *cobra.Command,
	registry *versioning.Registry,
	repoProvider resolvers.ComponentVersionRepositoryResolver,
	fromSpec *compref.Ref,
	sourceComponents []string,
) ([]transfer.ComponentID, error) {
	constraint, err := cmd.Flags().GetString(FlagConstraint)
	if err != nil {
		return nil, fmt.Errorf("getting constraint flag failed: %w", err)
	}
	latestOnly, err := cmd.Flags().GetBool(FlagLatest)
	if err != nil {
		return nil, fmt.Errorf("getting latest flag failed: %w", err)
	}

	repositorySource := sourceComponents != nil

	if !repositorySource && (fromSpec.Version != "" || fromSpec.Digest != "") {
		// The transfer verifies a digest pin against the descriptor it transfers.
		pinned, err := ocm.DigestPin(fromSpec)
		if err != nil {
			return nil, err
		}
		if cmd.Flags().Changed(FlagConstraint) {
			slog.WarnContext(ctx, fmt.Sprintf("--%s has no effect when a version is already specified in the reference", FlagConstraint))
		}
		if cmd.Flags().Changed(FlagLatest) {
			slog.WarnContext(ctx, fmt.Sprintf("--%s has no effect when a version is already specified in the reference", FlagLatest))
		}
		version := fromSpec.Version
		if version == "" {
			// A reference pinned to an OCI digest may omit the version: take it from the pinned artifact.
			repo, err := repoProvider.GetComponentVersionRepositoryForComponent(ctx, fromSpec.Component, "")
			if err != nil {
				return nil, fmt.Errorf("could not access ocm repository: %w", err)
			}
			_, desc, err := ocm.GetPinnedComponentVersion(ctx, repo, fromSpec)
			if err != nil {
				return nil, fmt.Errorf("resolving the version of the pinned component failed: %w", err)
			}
			version = desc.Component.Version
		}
		return []transfer.ComponentID{{Component: fromSpec.Component, Version: version, Digest: pinned}}, nil
	}

	components := sourceComponents
	if !repositorySource {
		components = []string{fromSpec.Component}
	}

	var componentIDs []transfer.ComponentID
	for _, component := range components {
		repo, err := repoProvider.GetComponentVersionRepositoryForComponent(ctx, component, "")
		if err != nil {
			return nil, fmt.Errorf("could not access ocm repository: %w", err)
		}
		versions, err := ocm.VersionsWithFiltering(ctx, component, repo, ocm.VersionOptions{
			SemverConstraint: constraint,
			LatestOnly:       latestOnly,
			Registry:         registry,
		})
		if err != nil {
			return nil, fmt.Errorf("listing and filtering component versions failed: %w", err)
		}
		for _, v := range versions {
			componentIDs = append(componentIDs, transfer.ComponentID{Component: component, Version: v})
		}
	}
	if len(componentIDs) == 0 {
		msg := "no versions found"
		if !repositorySource {
			msg = fmt.Sprintf("no versions found for component %q", fromSpec.Component)
		}
		if constraint != "" {
			msg += fmt.Sprintf(" matching constraint %q", constraint)
		}
		if latestOnly {
			msg += " (latest only)"
		}
		return nil, errors.New(msg)
	}

	return componentIDs, nil
}

// listComponentsFromRepository lists the component names contained in a repository.
// Component listing currently supports CTF repositories only, which covers the common
// "transfer a whole transport archive" case.
func listComponentsFromRepository(ctx context.Context, pm *manager.PluginManager, repository runtime.Typed) ([]string, error) {
	if _, ok := repository.(*ctfv1.Repository); !ok {
		return nil, fmt.Errorf("component listing in repositories of type %T is not supported; specify a component in the source reference", repository)
	}

	lister, err := pm.ComponentListerRegistry.GetComponentLister(ctx, repository, nil)
	if err != nil {
		return nil, fmt.Errorf("could not get component lister: %w", err)
	}

	var componentNames []string
	if err := lister.ListComponents(ctx, "", func(names []string) error {
		componentNames = append(componentNames, names...)
		return nil
	}); err != nil {
		return nil, fmt.Errorf("could not list components: %w", err)
	}

	return componentNames, nil
}

func renderTGD(tgd *transformv1alpha1.TransformationGraphDefinition, format string) (io.ReadCloser, error) {
	switch format {
	case render.OutputFormatJSON.String():
		read, write := io.Pipe()
		encoder := jsontext.NewEncoder(write, jsontext.WithIndent("  "))
		go func() {
			err := json.MarshalEncode(encoder, tgd, runtime.JSONOptions)
			_ = write.CloseWithError(err)
		}()
		return read, nil
	case render.OutputFormatNDJSON.String():
		read, write := io.Pipe()
		encoder := jsontext.NewEncoder(write)
		go func() {
			err := json.MarshalEncode(encoder, tgd, runtime.JSONOptions)
			_ = write.CloseWithError(err)
		}()
		return read, nil
	case render.OutputFormatYAML.String():
		data, err := yaml.Marshal(tgd)
		if err != nil {
			return nil, err
		}
		return io.NopCloser(bytes.NewReader(data)), nil
	default:
		return nil, fmt.Errorf("invalid output format %q", format)
	}
}

// tempFolder returns the temporary folder of the filesystem configuration (which
// --temp-folder overrides), or "" for the default of the operating system.
func tempFolder(octx *ocmctx.Context) string {
	if cfg := octx.FilesystemConfig(); cfg != nil && cfg.TempFolder != nil {
		return *cfg.TempFolder
	}
	return ""
}
