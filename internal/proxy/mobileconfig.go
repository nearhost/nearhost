package proxy

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"

	"howett.net/plist"
)

// profilePayload is one payload of a configuration profile, or the profile
// itself, as Apple's Configuration Profile Reference names its keys.
type profilePayload struct {
	PayloadType        string `plist:"PayloadType"`
	PayloadVersion     int    `plist:"PayloadVersion"`
	PayloadIdentifier  string `plist:"PayloadIdentifier"`
	PayloadUUID        string `plist:"PayloadUUID"`
	PayloadDisplayName string `plist:"PayloadDisplayName"`
	PayloadDescription string `plist:"PayloadDescription,omitempty"`
	PayloadContent     any    `plist:"PayloadContent"`
	CertificateName    string `plist:"PayloadCertificateFileName,omitempty"`
}

// mobileconfig is a configuration profile that installs rootDER, the local
// CA's root certificate, as a trusted root: one com.apple.security.root
// payload, with fresh UUIDs. iOS replaces a profile by a new one with the same
// identifier, so that is the root's own: the same CA installed again replaces
// itself, and that of another machine stays. In Settings the profile has the
// name of machine, this one, or caName when that is "".
func mobileconfig(rootDER []byte, caName, machine string) []byte {
	sum := sha256.Sum256(rootDER)
	id := "dev.nearhost.ca." + hex.EncodeToString(sum[:8])
	name := "Nearhost: " + caName
	if machine != "" {
		name = "Nearhost on " + machine
	}
	root := profilePayload{
		PayloadType:        "com.apple.security.root",
		PayloadVersion:     1,
		PayloadIdentifier:  id + ".root",
		PayloadUUID:        newUUID(),
		PayloadDisplayName: caName,
		PayloadContent:     rootDER,
		CertificateName:    "nearhost-root.cer",
	}
	profile := profilePayload{
		PayloadType:        "Configuration",
		PayloadVersion:     1,
		PayloadIdentifier:  id,
		PayloadUUID:        newUUID(),
		PayloadDisplayName: name,
		PayloadDescription: "Trusts the certificate authority Nearhost signs its sites with, so this device can open them.",
		PayloadContent:     []profilePayload{root},
	}
	out, err := plist.MarshalIndent(profile, plist.XMLFormat, "\t")
	if err != nil {
		// Only strings, ints and bytes go in, which always encode.
		panic(fmt.Sprintf("proxy: mobileconfig: %v", err))
	}
	return out
}

// newUUID is a random (version 4) UUID, in upper case as Apple writes them.
func newUUID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic(fmt.Sprintf("proxy: no randomness: %v", err))
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%X-%X-%X-%X-%X", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}
