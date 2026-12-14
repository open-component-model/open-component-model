//go:build windows

package chartmodel_test

import "errors"

// makeFifo reports that windows has no named pipes in the file system.
func makeFifo(string) error {
	return errors.New("fifos are not available on windows")
}
