package componentversion

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os/exec"
	"path/filepath"
	"time"

	genericv1 "ocm.software/open-component-model/bindings/go/configuration/generic/v1/spec"
	httpclient "ocm.software/open-component-model/bindings/go/http"
	httpv1alpha1 "ocm.software/open-component-model/bindings/go/http/spec/config/v1alpha1"
	"ocm.software/open-component-model/bindings/go/scan"
	"ocm.software/open-component-model/bindings/go/scan/grype"
	grypev1alpha1 "ocm.software/open-component-model/bindings/go/scan/grype/spec/config/v1alpha1"
	"ocm.software/open-component-model/bindings/go/scan/license"
	"ocm.software/open-component-model/bindings/go/scan/service"
	scanv1alpha1 "ocm.software/open-component-model/bindings/go/scan/spec/config/v1alpha1"
	"ocm.software/open-component-model/bindings/go/scan/trivy"
	trivyv1alpha1 "ocm.software/open-component-model/bindings/go/scan/trivy/spec/config/v1alpha1"
)

// userAgent is what the command calls itself towards a scanner service.
const userAgent = "ocm-scan"

// localScannerNames returns the names of the scanners that run in this process.
func localScannerNames() []string {
	return []string{trivy.Name, grype.Name, license.Name}
}

// scannerSetup has what it takes to make the scanner of a name.
type scannerSetup struct {
	config       *genericv1.Config
	logger       *slog.Logger
	tempDir      string
	skipDBUpdate bool
	javaDB       bool
}

// setUpScanner returns the scanner of the given name, ready to scan, and what it declares
// about itself.
//
// A scanner service configured under the name in the scan configuration is used when
// there is one. Otherwise the name is one of the local scanners; the tools they run
// have their databases loaded here, and downloaded when that is due.
func (s *scannerSetup) setUpScanner(ctx context.Context, name string) (scan.Scanner, scan.Capabilities, error) {
	scanner, err := s.buildScanner(ctx, name)
	if err != nil {
		return nil, scan.Capabilities{}, err
	}
	capabilities, err := scanner.Capabilities(ctx)
	if err != nil {
		return nil, scan.Capabilities{}, fmt.Errorf("scanner %q is not ready: %w", name, err)
	}
	return scanner, capabilities, nil
}

// configuredSBOMFrom returns the scanner the scan configuration names as the one whose SBOMs the
// scanner of the given name is given, "" when it names none.
func (s *scannerSetup) configuredSBOMFrom(name string) string {
	scanConfig, err := scanv1alpha1.LookupConfig(s.config)
	if err != nil {
		// An invalid configuration was reported when the scanner was made.
		return ""
	}
	entry, _ := scanConfig.Scanner(name)
	return entry.SBOMFrom
}

func (s *scannerSetup) buildScanner(ctx context.Context, name string) (scan.Scanner, error) {
	scanConfig, err := scanv1alpha1.LookupConfig(s.config)
	if err != nil {
		return nil, fmt.Errorf("could not get scan configuration: %w", err)
	}
	if entry, ok := scanConfig.Scanner(name); ok {
		// The databases of a scanner service are its own business.
		for flag, given := range map[string]bool{FlagSkipDBUpdate: s.skipDBUpdate, FlagJavaDB: s.javaDB} {
			if given {
				s.logger.Warn("flag has no effect on a scanner service of the scan configuration",
					slog.String("flag", "--"+flag), slog.String("scanner", name))
			}
		}
		return s.newRemoteScanner(entry)
	}

	switch name {
	case trivy.Name:
		cfg, err := trivyv1alpha1.LookupConfig(s.config)
		if err != nil {
			return nil, fmt.Errorf("could not get trivy scanner configuration: %w", err)
		}
		if err := checkToolExecutable(name, cfg.Binary); err != nil {
			return nil, err
		}
		opts := []trivy.Option{trivy.WithConfig(cfg), trivy.WithTempDir(s.tempDir)}
		databases := "vulnerability and Java index databases (about 1 GiB)"
		if !s.javaDB {
			// Its Java index database is a gigabyte that few scans need: it is downloaded
			// on request, and a scan that needs it says so.
			opts = append(opts, trivy.WithOptionalJavaDB())
			databases = "vulnerability database"
		}
		if s.skipDBUpdate {
			// The scan was asked to use the database that is there, whatever its age.
			opts = append(opts, trivy.WithoutDBMaxAge())
		}
		scanner := trivy.New(opts...)
		return scanner, s.loadOrRefreshToolDatabases(ctx, toolDatabases{
			tool: name, what: databases,
			load: scanner.LoadDB, refresh: scanner.RefreshDB, due: scanner.RefreshDue,
			notReady: trivy.ErrNotReady, noExecutable: trivy.ErrNoExecutable,
		})
	case grype.Name:
		cfg, err := grypev1alpha1.LookupConfig(s.config)
		if err != nil {
			return nil, fmt.Errorf("could not get grype scanner configuration: %w", err)
		}
		if err := checkToolExecutable(name, cfg.Binary); err != nil {
			return nil, err
		}
		scanner := grype.New(grype.WithConfig(cfg), grype.WithTempDir(s.tempDir))
		return scanner, s.loadOrRefreshToolDatabases(ctx, toolDatabases{
			tool: name, what: "vulnerability database",
			load: scanner.LoadDB, refresh: scanner.RefreshDB, due: scanner.RefreshDue,
			notReady: grype.ErrNotReady, noExecutable: grype.ErrNoExecutable,
		})
	case license.Name:
		return license.New(), nil
	default:
		return nil, fmt.Errorf("unknown scanner %q: it is neither a scanner of the scan configuration nor one of the local scanners %v", name, localScannerNames())
	}
}

// newRemoteScanner returns the scanner service of a scan configuration entry.
func (s *scannerSetup) newRemoteScanner(entry scanv1alpha1.Scanner) (scan.Scanner, error) {
	httpConfig, err := httpv1alpha1.ResolveHTTPConfig(s.config)
	if err != nil {
		return nil, fmt.Errorf("could not get http configuration: %w", err)
	}
	client, err := service.NewClient(entry.Endpoint, httpclient.New(httpclient.WithConfig(httpConfig)), service.WithUserAgent(userAgent))
	if err != nil {
		return nil, fmt.Errorf("scanner %q: %w", entry.Name, err)
	}
	// The timeout of an entry is set, to its default when it is not configured.
	return &bounded{Scanner: service.NewRemote(client), timeout: time.Duration(*entry.Timeout)}, nil
}

// bounded gives every scan of a scanner the timeout its configuration sets.
type bounded struct {
	scan.Scanner
	timeout time.Duration
}

func (b *bounded) Scan(ctx context.Context, req scan.Request) (*scan.Report, error) {
	ctx, cancel := context.WithTimeout(ctx, b.timeout)
	defer cancel()
	return b.Scanner.Scan(ctx, req)
}

// checkToolExecutable checks that the tool of a local scanner can be found, before anything is done
// with it.
func checkToolExecutable(name, binary string) error {
	if _, err := exec.LookPath(binary); err != nil {
		where := "on PATH"
		if filepath.Base(binary) != binary {
			where = "at " + binary
		}
		return fmt.Errorf("%s not found %s: install it or configure a scanner endpoint in scan.config: %w", name, where, err)
	}
	return nil
}

// toolDatabases is how the databases of a tool are loaded and refreshed.
type toolDatabases struct {
	// tool names the tool and what names its databases in messages.
	tool, what string
	// load looks at the databases that are there, refresh downloads them.
	load, refresh func(context.Context) error
	// due says, after load, whether refresh has anything to do.
	due func() bool
	// notReady is matched by the error of load when a database is missing, noExecutable
	// when the tool cannot be started.
	notReady, noExecutable error
}

// loadOrRefreshToolDatabases makes a tool ready to scan: with the databases that are there when they are
// fresh or must not be updated, else after downloading them.
func (s *scannerSetup) loadOrRefreshToolDatabases(ctx context.Context, db toolDatabases) error {
	err := db.load(ctx)
	switch {
	case errors.Is(err, db.noExecutable):
		return fmt.Errorf("%s cannot be run: install it or configure a scanner endpoint in scan.config: %w", db.tool, err)
	case s.skipDBUpdate && err != nil:
		return fmt.Errorf("%s cannot scan with the databases that are there, and --%s keeps it from downloading them: %w", db.tool, FlagSkipDBUpdate, err)
	case s.skipDBUpdate:
		return nil
	case err != nil && !errors.Is(err, db.notReady):
		return fmt.Errorf("%s: %w", db.tool, err)
	case !db.due():
		return nil
	}

	started := time.Now()
	attributes := []any{slog.String("scanner", db.tool), slog.String("databases", db.what)}
	if err != nil {
		// Nothing is written to the output until this is done: say why.
		s.logger.Info("downloading scanner databases, this can take a few minutes", attributes...)
	} else {
		s.logger.Info("updating scanner databases", attributes...)
	}
	if err := db.refresh(ctx); err != nil {
		return fmt.Errorf("updating the %s %s failed (with --%s the ones that are there are used): %w", db.tool, db.what, FlagSkipDBUpdate, err)
	}
	s.logger.Info("scanner databases are up to date", append(attributes, slog.String("took", time.Since(started).Round(time.Millisecond).String()))...)
	return nil
}
