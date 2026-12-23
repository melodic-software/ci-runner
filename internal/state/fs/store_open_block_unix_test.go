//go:build !windows

package statefs

import "os"

func blockObservedOpen(path string) (func(), error) {
	target := path + ".blocked"
	if err := os.Rename(path, target); err != nil {
		return nil, err
	}
	if err := os.Symlink(path, path); err != nil {
		return nil, err
	}
	return func() { _ = os.Rename(target, path) }, nil
}
