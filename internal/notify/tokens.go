package notify

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nearhost/nearhost/internal/config"
	"github.com/nearhost/nearhost/internal/report"
)

const (
	// tokenPrefix starts every sender's token, so that one is known for what
	// it is wherever it turns up.
	tokenPrefix = "nhs_"
	// touchEvery is the least time between two saves of a token's last use.
	touchEvery = time.Minute
)

var (
	tokenName = regexp.MustCompile(`^[A-Za-z0-9._-]{1,32}$`)
	tokenHash = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// TokenInfo is a sender's token without its secret.
type TokenInfo struct {
	Name     string
	Created  time.Time
	LastUsed time.Time // zero until it is used
}

// tokenRecord is one token in the file. Hash is its SHA-256: the token itself
// is never stored.
type tokenRecord struct {
	Name    string    `json:"name"`
	Hash    string    `json:"hash"`
	Created time.Time `json:"created"`
}

// usable reports whether r is a record Add could have made. The names it alone
// refuses, . and .., count as usable, so that a file with one still opens and
// the token can be removed.
func (r tokenRecord) usable() bool {
	return tokenName.MatchString(r.Name) && tokenHash.MatchString(r.Hash)
}

type tokensData struct {
	Tokens []tokenRecord `json:"tokens"`
	// Peer are those of the core this one is linked with, and Applied is the
	// digest of that core's State that they are from.
	Peer    []TokenHash `json:"peer,omitempty"`
	Applied string      `json:"applied,omitempty"`
}

// tokenUse is when a token was last used. Hash is the start of the token's own,
// so that a new token with an old one's name doesn't take over its time.
type tokenUse struct {
	Hash string    `json:"hash"`
	At   time.Time `json:"at"`
}

// Tokens is the file of senders' tokens at one path. A token lets a script or
// an app on the network send notifications, and nothing else. While the file
// can't be read no token passes, and it is not written over. It is safe for
// concurrent use.
//
// The file is read each time it is needed, so that a token another process
// removes stops passing at once. Nothing guards it against two processes that
// change it at the same moment, so nearhost notify token goes through the
// control socket whenever a core runs, and opens the file only when none does.
//
// When each token was last used is in a file beside it, so that a send never
// writes the tokens. Only Check writes that one. It is for the user to see:
// without it, a token was never used.
type Tokens struct {
	path string
	now  func() time.Time

	mu   sync.Mutex
	used map[string]tokenUse // by the token's name; nil until it is read

	onChange func() // see OnChange
}

// OpenTokens returns the tokens whose file is at path; now is the clock their
// use is timed by. The file and its directory are made by the first Add.
func OpenTokens(path string, now func() time.Time) *Tokens {
	return &Tokens{path: path, now: now}
}

// hashToken is the SHA-256 of token, as the file has it.
func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// read returns the tokens in the file, none when there is no file. The caller
// holds t.mu.
func (t *Tokens) read() (tokensData, error) {
	data, err := os.ReadFile(t.path)
	if errors.Is(err, fs.ErrNotExist) {
		return tokensData{}, nil
	}
	if err != nil {
		return tokensData{}, t.fileError("Nearhost can't read %s.", err)
	}
	var d tokensData
	// Unmarshal takes null without an error, so the object is checked for.
	// Its error is left out, as it can quote the file.
	if !bytes.HasPrefix(bytes.TrimSpace(data), []byte("{")) || json.Unmarshal(data, &d) != nil ||
		slices.ContainsFunc(d.Tokens, func(r tokenRecord) bool { return !r.usable() }) ||
		slices.ContainsFunc(d.Peer, func(h TokenHash) bool { return !h.Usable() }) {
		return tokensData{}, t.fileError("Nearhost can't understand %s, so it is left as it is.", nil)
	}
	return d, nil
}

// TokenFileAdvice is what to do about a token file that can't be used.
const TokenFileAdvice = "Repair the file, or delete it and make each sender a new token."

// fileError says the file can't be used; format takes its path. cause may be
// nil.
func (t *Tokens) fileError(format string, cause error) error {
	return report.Errorf(report.NotifyTokenFile, format, t.path).Wrap(cause).
		Then(TokenFileAdvice)
}

// save writes d, which came from read. The caller holds t.mu.
func (t *Tokens) save(d tokensData) error {
	if err := os.MkdirAll(filepath.Dir(t.path), 0o700); err != nil {
		return err
	}
	return writeJSON(t.path, d)
}

// saveOwn is save for a change to this core's own, which OnChange's are told
// of.
func (t *Tokens) saveOwn(d tokensData) error {
	err := t.save(d)
	if err == nil && t.onChange != nil {
		t.onChange()
	}
	return err
}

// writeJSON writes v to the file at path, for the user alone to read.
func writeJSON(path string, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return config.WritePrivate(path, append(data, '\n'))
}

// indexToken is where the token called name is in tokens, or -1.
func indexToken(tokens []tokenRecord, name string) int {
	return slices.IndexFunc(tokens, func(r tokenRecord) bool { return r.Name == name })
}

// usedPath is the file of when the tokens were last used.
func (t *Tokens) usedPath() string {
	return strings.TrimSuffix(t.path, ".json") + "-used.json"
}

// lastUsed is when the token r was last used, zero if that isn't known. The
// caller holds t.mu.
func (t *Tokens) lastUsed(r tokenRecord) time.Time {
	if t.used == nil {
		data, err := os.ReadFile(t.usedPath())
		if err != nil || json.Unmarshal(data, &t.used) != nil || t.used == nil {
			t.used = map[string]tokenUse{}
		}
	}
	if u := t.used[r.Name]; u.Hash == hashStart(r) {
		return u.At
	}
	return time.Time{}
}

// hashStart is as much of r's hash as tells it from another token of its name.
func hashStart(r tokenRecord) string { return r.Hash[:16] }

// touch keeps that the token r, one of tokens, was used now, and forgets those
// that are gone. An error is left out: a send goes on without it. The time is
// held all the same, so that the next try to save it is a minute away too. The
// caller holds t.mu.
func (t *Tokens) touch(tokens []tokenRecord, r tokenRecord, now time.Time) {
	used := map[string]tokenUse{}
	for _, other := range tokens {
		if at := t.lastUsed(other); !at.IsZero() {
			used[other.Name] = tokenUse{hashStart(other), at}
		}
	}
	used[r.Name] = tokenUse{hashStart(r), now}
	t.used = used
	_ = writeJSON(t.usedPath(), used)
}

// Add makes a token called name and returns it: a secret that is told this
// once.
func (t *Tokens) Add(name string) (token string, err error) {
	if !tokenName.MatchString(name) {
		return "", report.Errorf(report.NotifyInvalid, "A token's name must be 1 to 32 letters, digits, dots, underscores or hyphens.")
	}
	// In the API's path to remove a token, either would be a folder.
	if name == "." || name == ".." {
		return "", report.Errorf(report.NotifyInvalid, "A token's name can't be . or .. alone.")
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	d, err := t.read()
	if err != nil {
		return "", err
	}
	if indexToken(d.Tokens, name) >= 0 {
		return "", report.Errorf(report.NotifyTokenExists, "There is already a token with that name.").
			Then("Choose another name, or remove that token first.")
	}
	b := make([]byte, 32)
	rand.Read(b) // never fails
	token = tokenPrefix + base64.RawURLEncoding.EncodeToString(b)
	d.Tokens = append(d.Tokens, tokenRecord{Name: name, Hash: hashToken(token), Created: t.now()})
	if err := t.saveOwn(d); err != nil {
		return "", err
	}
	return token, nil
}

// List returns this core's own tokens, oldest first.
func (t *Tokens) List() ([]TokenInfo, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	d, err := t.read()
	if err != nil {
		return nil, err
	}
	list := make([]TokenInfo, len(d.Tokens))
	for i, r := range d.Tokens {
		list[i] = TokenInfo{Name: r.Name, Created: r.Created, LastUsed: t.lastUsed(r)}
	}
	return list, nil
}

// Remove ends the token called name at once. One of the other core's is only
// that core's to remove, and is an error with the code link.other-token.
func (t *Tokens) Remove(name string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	d, err := t.read()
	if err != nil {
		return err
	}
	i := indexToken(d.Tokens, name)
	switch {
	case i >= 0:
		d.Tokens = slices.Delete(d.Tokens, i, i+1)
		return t.saveOwn(d)
	case slices.ContainsFunc(d.Peer, func(h TokenHash) bool { return h.Name == name }):
		return report.Errorf(report.LinkOtherToken, "That token was made on the machine this one is linked with, and only that one can remove it.").
			Step("On that machine, run:", "nearhost notify token remove "+name)
	}
	return report.Errorf(report.NotifyTokenUnknown, "There is no token with that name.")
}

// Check returns the name of token, and false when it is none of those held,
// this core's own or the other core's. It compares it with every one in
// constant time, and keeps when one of its own was used, at most once a minute.
func (t *Tokens) Check(token string) (name string, ok bool) {
	h := []byte(hashToken(token))
	t.mu.Lock()
	defer t.mu.Unlock()
	d, err := t.read()
	if err != nil {
		return "", false
	}
	found := -1
	for i, r := range d.Tokens {
		if subtle.ConstantTimeCompare([]byte(r.Hash), h) == 1 {
			found = i
		}
	}
	for _, r := range d.Peer {
		if subtle.ConstantTimeCompare([]byte(r.Hash), h) == 1 {
			name, ok = r.Name, true
		}
	}
	if found < 0 {
		return name, ok
	}
	r, now := d.Tokens[found], t.now()
	// The time is in the future when the clock has been put back.
	if last := t.lastUsed(r); last.After(now) || now.Sub(last) >= touchEvery {
		t.touch(d.Tokens, r, now)
	}
	return r.Name, true
}
