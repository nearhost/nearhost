//go:build !linux && !darwin && !windows

package documents

import (
	"errors"
	"os"
)

// openedPath gives errors.ErrUnsupported, as this system has no call that
// names an open file. LocalFS compares the file's identity instead (sameFileAt).
func openedPath(*os.File) (string, error) {
	return "", errors.ErrUnsupported
}

// openToName is not asked here, as openedPath names nothing.
func openToName(string) (*os.File, error) { return nil, errors.ErrUnsupported }
