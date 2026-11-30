// Package chartfile reads the metadata of Helm charts and packages chart directories.
//
// It stays off Helm's chart model (helm.sh/helm/v4/pkg/chart and everything importing it,
// such as the loader, getter, downloader, repo and registry packages): that model reads
// its default capabilities from the client-go scheme at package initialisation, which
// links all of k8s.io/api and client-go into every importing binary. Only Helm packages
// free of Kubernetes dependencies are used here: the archive reader with its path and
// size checks, and the .helmignore rules.
package chartfile

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/Masterminds/semver/v3"
	"helm.sh/helm/v4/pkg/chart/loader/archive"
	"sigs.k8s.io/yaml"
)

// Name is the name of the file describing a chart, in the root of the chart.
const Name = "Chart.yaml"

var utf8BOM = []byte{0xEF, 0xBB, 0xBF}

// Metadata is the part of a Chart.yaml that identifies the chart.
type Metadata struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

// validate applies Helm's rules for the name and version of a chart. Both end up in file
// names and archive paths, so a name must be a single path element.
func (m *Metadata) validate() error {
	switch {
	case m.Name == "":
		return errors.New("chart.metadata.name is required")
	case m.Name == "." || m.Name == ".." || strings.ContainsAny(m.Name, `/\`):
		return fmt.Errorf("chart.metadata.name %q is invalid", m.Name)
	case m.Version == "":
		return errors.New("chart.metadata.version is required")
	}
	if _, err := semver.NewVersion(m.Version); err != nil {
		return fmt.Errorf("chart.metadata.version %q is invalid", m.Version)
	}
	return nil
}

// Load reads the metadata of the chart at path, which is a chart directory or a packaged
// chart (.tgz). A packaged chart is read completely, so that an archive Helm refuses to
// load (paths leaving the chart, exceeded size limits) is refused here as well.
func Load(path string) (*Metadata, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if fi.IsDir() {
		data, err := os.ReadFile(filepath.Join(path, Name))
		if err != nil {
			return nil, err
		}
		return parse(bytes.TrimPrefix(data, utf8BOM))
	}

	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()

	if err := archive.EnsureArchive(path, file); err != nil {
		return nil, err
	}
	return LoadArchive(file)
}

// LoadArchive reads the metadata of the packaged chart (.tgz) in r.
func LoadArchive(r io.Reader) (*Metadata, error) {
	files, err := archive.LoadArchiveFiles(r)
	if err != nil {
		return nil, err
	}
	for _, file := range files {
		if file.Name == Name {
			return parse(file.Data)
		}
	}
	return nil, fmt.Errorf("%s file is missing", Name)
}

func parse(data []byte) (*Metadata, error) {
	meta := &Metadata{}
	if err := yaml.Unmarshal(data, meta); err != nil {
		return nil, fmt.Errorf("cannot load %s: %w", Name, err)
	}
	if err := meta.validate(); err != nil {
		return nil, err
	}
	return meta, nil
}
