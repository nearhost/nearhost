package setup

import (
	"strings"

	"github.com/nearhost/nearhost/internal/report"
)

// SSHFailureCode is the code of ssh refusing to reach a host, from what ssh
// wrote on its standard error: a changed or unknown host key, a refused
// login, or else the host not being reached.
func SSHFailureCode(stderr string) report.Code {
	switch {
	case strings.Contains(stderr, "REMOTE HOST IDENTIFICATION HAS CHANGED"):
		return report.SSHHostKeyChanged
	case strings.Contains(stderr, "Host key verification failed"):
		return report.SSHHostKeyUnknown
	case strings.Contains(stderr, "Permission denied"), strings.Contains(stderr, "Too many authentication failures"):
		return report.SSHAuthFailed
	}
	return report.SSHUnreachable
}
