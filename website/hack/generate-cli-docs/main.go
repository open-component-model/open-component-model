// Command generate-cli-docs writes the OCM v1 CLI reference
// (website/content_versioned/version-legacy/docs/reference/ocm-cli) from the
// cobra command tree of ocm.software/ocm.
//
// It is built inside an ocm v1 source tree at the release tag, so it compiles
// against exactly the dependencies of that release. The go.mod next to this
// file only keeps the directory out of the website module; it has no requires.
// The workflow .github/workflows/website-v1-update-cli-docs.yaml runs it. To run
// it locally (website = this repository's website directory):
//
//	git clone --depth 1 --branch <tag> https://github.com/open-component-model/ocm ocm-v1
//	mkdir ocm-v1/hack/website-cli-docs
//	cp website/hack/generate-cli-docs/*.go ocm-v1/hack/website-cli-docs/
//	cd ocm-v1 && go run ./hack/website-cli-docs --output-dir=<website>/content_versioned/version-legacy/docs/reference/ocm-cli
//
// Use the Go version from ocm-v1/go.mod (GOTOOLCHAIN=go<version> if the local
// Go is newer): some releases do not build with a newer Go.
package main

import (
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"

	clictx "ocm.software/ocm/api/cli"
	"ocm.software/ocm/cmds/ocm/app"
)

// Shared string constants used across the generator.
const (
	rootCmdName   = "ocm"
	rootDocName   = "ocm-cli"
	indexFileName = "_index.md"
)

// Lists commands that should be excluded from generated docs.
var commandDenyList = []string{
	"bootstrap",
	"cache",
	"completion",
	"controller",
	"credentials",
	"execute",
	"hash",
	"help",
	"install",
	"oci",
	rootCmdName,
	"toi",
	"version",
}

// Parses flags and runs the generator.
func main() {
	var outputDir string

	flag.StringVar(&outputDir, "output-dir", "./content/docs/reference/ocm-cli", "output directory for generated docs")
	flag.Parse()

	if outputDir == "" {
		log.Fatal("Flag -output-dir is required")
	}

	if err := run(outputDir); err != nil {
		log.Fatal(err)
	}
}

// Generates CLI docs into the provided output directory.
func run(dir string) error {
	log.Println("Generating docs for OCM CLI")

	if err := os.RemoveAll(dir); err != nil {
		return fmt.Errorf("error clearing output directory: %w", err)
	}

	if err := os.MkdirAll(dir, os.ModePerm); err != nil {
		return fmt.Errorf("error creating output directory: %w", err)
	}

	cmd := app.NewCliCommand(clictx.DefaultContext())

	for _, subCmd := range cmd.Commands() {
		if slices.Contains(commandDenyList, subCmd.Name()) {
			cmd.RemoveCommand(subCmd)
		}
	}

	cmdToLink := buildCmdToLink("docs/reference/ocm-cli")
	if err := genMarkdownTreeCustom(cmd, dir, rootDocName, cmdToLink); err != nil {
		return fmt.Errorf("error generating markdown: %w", err)
	}

	if err := genIndexForRootHelpTopics(filepath.Join(dir, "help")); err != nil {
		return fmt.Errorf("error generating ocm index: %w", err)
	}

	log.Printf("Docs successfully written to %s\n", dir)

	return nil
}
