package chartfile

import (
	"archive/tar"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"

	"helm.sh/helm/v4/pkg/chart/loader/archive"
	"helm.sh/helm/v4/pkg/ignore"

	"ocm.software/open-component-model/bindings/go/blob/compression/gzippool"
)

// Package archives the chart directory dir, whose metadata is meta, as
// <name>-<version>.tgz in outDir and returns the path of the archive.
//
// The archive has the layout of `helm package`: every file sits below a directory named
// after the chart, Chart.yaml first, and files matching .helmignore are left out. Unlike
// `helm package`, the files are archived as they are on disk: Chart.yaml and Chart.lock
// are not rewritten and packaged subcharts in charts/ stay packaged. Symbolic links
// contribute the content they point to, and Helm's size limit for a chart applies.
func Package(dir string, meta *Metadata, outDir string) (_ string, err error) {
	rules := ignore.Empty()
	switch parsed, err := ignore.ParseFile(filepath.Join(dir, ignore.HelmIgnore)); {
	case err == nil:
		rules = parsed
	case !errors.Is(err, fs.ErrNotExist):
		return "", fmt.Errorf("error reading %s: %w", ignore.HelmIgnore, err)
	}
	rules.AddDefaults()

	target := filepath.Join(outDir, meta.Name+"-"+meta.Version+".tgz")
	file, err := os.Create(target)
	if err != nil {
		return "", err
	}
	defer func() {
		if err = errors.Join(err, file.Close()); err != nil {
			err = errors.Join(err, os.Remove(target))
		}
	}()

	zipped := gzippool.Get(file)
	defer gzippool.Put(zipped)
	p := &packager{
		out:    tar.NewWriter(zipped),
		rules:  rules,
		root:   meta.Name,
		budget: archive.MaxDecompressedChartSize,
	}

	chartFile := filepath.Join(dir, Name)
	info, err := os.Stat(chartFile)
	if err != nil {
		return "", err
	}
	if err := p.addFile(chartFile, Name, info); err != nil {
		return "", err
	}
	if err := p.addDir(dir, ""); err != nil {
		return "", err
	}
	if err := errors.Join(p.out.Close(), zipped.Close()); err != nil {
		return "", fmt.Errorf("error finishing chart archive: %w", err)
	}
	return target, nil
}

type packager struct {
	out   *tar.Writer
	rules *ignore.Rules
	// root is the directory all files are archived below.
	root string
	// budget is what is left of the size Helm accepts for an unpacked chart.
	budget int64
}

// addDir archives the content of dir, whose path in the chart is rel.
func (p *packager) addDir(dir, rel string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := path.Join(rel, entry.Name())
		if name == Name {
			continue // archived first
		}
		full := filepath.Join(dir, entry.Name())
		// Stat, not the entry's Lstat: a symbolic link is archived as what it points to.
		info, err := os.Stat(full)
		if err != nil {
			return err
		}
		if p.rules.Ignore(name, info) {
			continue
		}
		if info.IsDir() {
			err = p.addDir(full, name)
		} else {
			err = p.addFile(full, name, info)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (p *packager) addFile(full, name string, info fs.FileInfo) (err error) {
	if !info.Mode().IsRegular() {
		return fmt.Errorf("cannot package irregular file %s", full)
	}
	size := info.Size()
	if size > p.budget {
		return fmt.Errorf("chart exceeds maximum decompressed size of %d bytes", archive.MaxDecompressedChartSize)
	}
	p.budget -= size

	file, err := os.Open(full)
	if err != nil {
		return err
	}
	defer func() {
		err = errors.Join(err, file.Close())
	}()

	if err := p.out.WriteHeader(&tar.Header{
		Name:    path.Join(p.root, name),
		Mode:    0o644,
		Size:    size,
		ModTime: info.ModTime(),
	}); err != nil {
		return err
	}
	if _, err := io.CopyN(p.out, file, size); err != nil {
		return fmt.Errorf("error reading %s: %w", full, err)
	}
	return nil
}
