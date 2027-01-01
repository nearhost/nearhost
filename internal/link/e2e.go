//go:build e2e

package link

import (
	"context"
	"net"
	"os"
	"time"
)

// This file is in builds made with the e2e tag alone, which the journeys in
// internal/e2e make and no release does. In such a build every other core is
// on this machine, whatever its name, so a journey needs no DNS and calls
// nothing else. The cores check each other as often as $NEARHOST_E2E_LINK_EVERY
// says, when it is set.
func init() {
	dial = func(ctx context.Context, network, addr string) (net.Conn, error) {
		_, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		return new(net.Dialer).DialContext(ctx, network, net.JoinHostPort("127.0.0.1", port))
	}
	if d, err := time.ParseDuration(os.Getenv("NEARHOST_E2E_LINK_EVERY")); err == nil && d > 0 {
		syncEvery = d
	}
}
