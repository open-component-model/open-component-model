package ocmconfig

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	filesystemv1alpha1 "ocm.software/open-component-model/bindings/go/configuration/filesystem/v1alpha1/spec"
	genericv1 "ocm.software/open-component-model/bindings/go/configuration/generic/v1/spec"
)

// TempDir creates the temporary directory of a process: a new directory "<name>-*" in the
// tempFolder of the filesystem.config.ocm.software in cfg, which defaults to the temporary
// directory of the system and has to exist.
//
// remove removes the directory with everything in it, and nothing outside the tempFolder.
// The process calls it once, when it ends.
func TempDir(cfg *genericv1.Config, name string) (dir string, remove func() error, err error) {
	filesystem, err := filesystemv1alpha1.LookupConfig(cfg)
	if err != nil {
		return "", nil, err
	}
	parent, err := os.OpenRoot(*filesystem.TempFolder)
	if err != nil {
		return "", nil, fmt.Errorf("temporary directory: %w", err)
	}
	dir, err = os.MkdirTemp(parent.Name(), name+"-")
	if err != nil {
		return "", nil, errors.Join(fmt.Errorf("temporary directory: %w", err), parent.Close())
	}
	return dir, func() error {
		return errors.Join(parent.RemoveAll(filepath.Base(dir)), parent.Close())
	}, nil
}
