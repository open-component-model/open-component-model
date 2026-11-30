package clitool

import (
	"errors"
	"os"
)

// ReplaceDir moves the directory source to target: how a driver puts a database its
// tool has downloaded beside the one in use into the place of that one.
//
// A directory that is at target is moved to aside first, and moved back when source
// cannot take its place, so that target is never left empty. aside must not exist, and
// is the caller's to remove. The three paths must be on one file system; every move is
// then a rename, and a tool that starts between the two renames finds no directory at
// target: the caller keeps its tool from running meanwhile.
func ReplaceDir(source, target, aside string) error {
	_, err := os.Stat(target)
	replaced := err == nil
	if replaced {
		if err := os.Rename(target, aside); err != nil {
			return err
		}
	}
	if err := os.Rename(source, target); err != nil {
		if replaced {
			err = errors.Join(err, os.Rename(aside, target))
		}
		return err
	}
	return nil
}
