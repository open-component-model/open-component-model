//go:build unix

package chartmodel_test

import "syscall"

// makeFifo creates a named pipe, an irregular file a chart must not contain.
func makeFifo(path string) error {
	return syscall.Mkfifo(path, 0o600)
}
