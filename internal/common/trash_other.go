//go:build !linux

package common

import (
	"errors"
	"os"
)

// The trash runs only in the Linux image. These keep the package building for
// the other systems the server supports.

func renameBetween(_ *os.Root, _ string, _ *os.Root, _ string) error {
	return errors.ErrUnsupported
}

func renameNoReplace(_ *os.Root, _ string, _ *os.Root, _ string) error {
	return errors.ErrUnsupported
}

func openDirAbove(_ *os.File) (*os.File, error) {
	return nil, errors.ErrUnsupported
}
