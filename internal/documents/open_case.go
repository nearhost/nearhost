//go:build !darwin

package documents

import "os"

// caseSensitive is asked on macOS alone: sameOpened compares case on the other
// systems whatever it says.
func caseSensitive(*os.File) bool { return true }
