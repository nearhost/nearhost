//go:build e2e

package cli

import "os"

// This file is in builds made with the e2e tag alone, which the journeys in
// internal/e2e make and no release does. In such a build Windows' firewall is
// neither asked nor changed: it is said to let this program in, so a journey can
// run a networked core. The journeys reach it over loopback, which no rule is
// needed for.
func init() {
	netshRun = func(...string) ([]byte, error) {
		exe, err := os.Executable()
		return []byte("Rule Name: Nearhost\r\nProgram: " + exe + "\r\n"), err
	}
}
