package proxy

import (
	"crypto/sha256"
	"fmt"
	"net/netip"
	"strconv"
	"strings"
)

// ProfileURLs are the plain-HTTP addresses of the certificate profile, one
// for each of addrs inside the allow ranges: a device on the network reaches
// the profile at one of them. Loopback, link-local and unspecified addresses
// are left out. IPv4 addresses come before IPv6, each in the order given. An
// IPv6 address is in brackets, and the port is left out when it is 80 or 0.
func ProfileURLs(addrs []netip.Addr, allow []string, httpPort int) []string {
	var prefixes []netip.Prefix
	for _, s := range allow {
		if p, err := netip.ParsePrefix(s); err == nil {
			prefixes = append(prefixes, p.Masked())
		}
	}
	suffix := ""
	if httpPort != 0 && httpPort != 80 {
		suffix = ":" + strconv.Itoa(httpPort)
	}
	var v4, v6 []string
	for _, a := range addrs {
		a = a.Unmap()
		if !a.IsValid() || a.IsLoopback() || a.IsLinkLocalUnicast() || a.IsUnspecified() {
			continue
		}
		in := false
		for _, p := range prefixes {
			if p.Contains(a) {
				in = true
				break
			}
		}
		if !in {
			continue
		}
		if a.Is4() {
			v4 = append(v4, "http://"+a.String()+suffix+"/profile.mobileconfig")
		} else {
			v6 = append(v6, "http://["+a.String()+"]"+suffix+"/profile.mobileconfig")
		}
	}
	return append(v4, v6...)
}

// RootFingerprint is the SHA-256 of the local CA's root certificate, as
// uppercase hex bytes separated by spaces, which is how iOS shows it.
func RootFingerprint(storageRoot string) (string, error) {
	root, err := RootCert(storageRoot)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(root.Raw)
	parts := make([]string, len(sum))
	for i, b := range sum {
		parts[i] = fmt.Sprintf("%02X", b)
	}
	return strings.Join(parts, " "), nil
}
