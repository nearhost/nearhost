//go:build !linux

package documents

import (
	"os"
	"testing"
)

// linkOpenFile is for Linux alone.
func linkOpenFile(*testing.T, *os.File, string) {}
