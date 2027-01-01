//go:build !windows

package documents

// driveRoot is asked on Windows alone: no other system has drives.
func driveRoot(string) string { return "" }
