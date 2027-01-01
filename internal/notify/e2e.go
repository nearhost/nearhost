//go:build e2e

package notify

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"os"
)

// This file is in builds made with the e2e tag alone, which the journeys in
// internal/e2e make and no release does. In such a build no push service is
// reached: every push goes to the address $NEARHOST_E2E_PUSH names, whose
// certificate isn't verified, and fails when it names none.
func init() {
	pushTransport = &http.Transport{
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			to := os.Getenv("NEARHOST_E2E_PUSH")
			if to == "" {
				return nil, errors.New("the e2e build reaches no push service: NEARHOST_E2E_PUSH is not set")
			}
			return new(net.Dialer).DialContext(ctx, network, to)
		},
		TLSClientConfig:   &tls.Config{InsecureSkipVerify: true},
		DisableKeepAlives: true,
	}
}
