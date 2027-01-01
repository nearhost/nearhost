//go:build !windows

package documents

// SystemDrive is "", as only Windows has drives.
func SystemDrive() string { return "" }
