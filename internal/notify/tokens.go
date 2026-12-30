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
	"sync"
	"time"

	"github.com/nearhost/nearhost/internal/report"
)

const (
	// tokenPrefix starts every sender's token, so that one is known for what
	// it is wherever it turns up.
	tokenPrefix = "nhs_"
	// touchEvery is the least time between two saves of a token's last use.
	touchEvery = time.Minute
)

var tokenName = regexp.MustCompile(`^[A-Za-z0-9._-]{1,32}$`)

// TokenInfo is a sender's token without its secret.
type TokenInfo struct {
	Name     string
	Created  time.Time
	LastUsed time.Time // zero until it is used
}

// tokenRecord is one token in the file. Hash is its SHA-256: the token itself
// is never stored.
type tokenRecord struct {
	Name     string    `json:"name"`
	Hash     string    `json:"hash"`
	Created  time.Time `json:"created"`
	LastUsed time.Time `json:"last_used,omitzero"`
}

type tokensData struct {
	Tokens []tokenRecord `json:"tokens"`
}

// Tokens is the file of senders' tokens at one path. A token lets a script or
// an app on the network send notifications, and nothing else. The file is read
// again whenever it has changed, as nearhost notify token changes it from
// another process. While it can't be read no token passes, and it is not
// written over. It is safe for concurrent use.
type Tokens struct {
	path string
	now  func() time.Time

	mu     sync.Mutex
	tokens []tokenRecord
	loaded bool      // tokens is what the file held at mtime and size
	mtime  time.Time // of the file as last read or written; zero for none
	size   int64
}

// OpenTokens returns the tokens whose file is at path; now is the clock their
// use is timed by. The file and its directory are made by the first Add.
func OpenTokens(path string, now func() time.Time) *Tokens {
	return &Tokens{path: path, now: now}
}

func hashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// refresh reads the file if it isn't as it was last read or written. The
// caller holds t.mu.
func (t *Tokens) refresh() error {
	info, err := os.Stat(t.path)
	if errors.Is(err, fs.ErrNotExist) {
		t.tokens, t.loaded, t.mtime, t.size = nil, true, time.Time{}, 0
		return nil
	}
	if err == nil && t.loaded && info.ModTime().Equal(t.mtime) && info.Size() == t.size {
		return nil
	}
	t.loaded = false
	var data []byte
	if err == nil {
		data, err = os.ReadFile(t.path)
	}
	if err != nil {
		return t.fileError("Nearhost can't read %s.", err)
	}
	var d tokensData
	// Unmarshal takes null without an error, so the object is checked for.
	// Its error is left out, as it can quote the file.
	if !bytes.HasPrefix(bytes.TrimSpace(data), []byte("{")) || json.Unmarshal(data, &d) != nil {
		return t.fileError("Nearhost can't understand %s, so it is left as it is.", nil)
	}
	t.tokens, t.loaded, t.mtime, t.size = d.Tokens, true, info.ModTime(), info.Size()
	return nil
}

// fileError says the file can't be used; format takes its path. cause may be
// nil.
func (t *Tokens) fileError(format string, cause error) error {
	return report.Errorf(report.NotifyTokenFile, format, t.path).Wrap(cause).
		Then("Repair the file, or delete it and make each sender a new token.")
}

// save writes tokens and then holds them. A change that could not be saved is
// not made. The caller holds t.mu and has refreshed.
func (t *Tokens) save(tokens []tokenRecord) error {
	data, err := json.MarshalIndent(tokensData{Tokens: tokens}, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(t.path), 0o700); err != nil {
		return err
	}
	if err := writePrivate(t.path, append(data, '\n')); err != nil {
		return err
	}
	t.tokens = tokens
	info, err := os.Stat(t.path)
	if t.loaded = err == nil; t.loaded {
		t.mtime, t.size = info.ModTime(), info.Size()
	}
	return nil
}

// index is where the token called name is, or -1. The caller holds t.mu.
func (t *Tokens) index(name string) int {
	return slices.IndexFunc(t.tokens, func(r tokenRecord) bool { return r.Name == name })
}

// Add makes a token called name and returns it: a secret that is told this
// once.
func (t *Tokens) Add(name string) (token string, err error) {
	if !tokenName.MatchString(name) {
		return "", report.Errorf(report.NotifyInvalid, "A token's name must be 1 to 32 letters, digits, dots, underscores or hyphens.")
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if err := t.refresh(); err != nil {
		return "", err
	}
	if t.index(name) >= 0 {
		return "", report.Errorf(report.NotifyTokenExists, "There is already a token with that name.").
			Then("Choose another name, or remove that token first.")
	}
	b := make([]byte, 32)
	rand.Read(b) // never fails
	token = tokenPrefix + base64.RawURLEncoding.EncodeToString(b)
	record := tokenRecord{Name: name, Hash: hashToken(token), Created: t.now()}
	if err := t.save(append(slices.Clone(t.tokens), record)); err != nil {
		return "", err
	}
	return token, nil
}

// List returns the tokens, oldest first.
func (t *Tokens) List() ([]TokenInfo, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if err := t.refresh(); err != nil {
		return nil, err
	}
	list := make([]TokenInfo, len(t.tokens))
	for i, r := range t.tokens {
		list[i] = TokenInfo{Name: r.Name, Created: r.Created, LastUsed: r.LastUsed}
	}
	return list, nil
}

// Remove ends the token called name at once.
func (t *Tokens) Remove(name string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if err := t.refresh(); err != nil {
		return err
	}
	i := t.index(name)
	if i < 0 {
		return report.Errorf(report.NotifyTokenUnknown, "There is no token with that name.")
	}
	return t.save(slices.Delete(slices.Clone(t.tokens), i, i+1))
}

// Check returns the name of token, and false when it is none of those held. It
// compares it with every one in constant time, and keeps when it was used, at
// most once a minute.
func (t *Tokens) Check(token string) (name string, ok bool) {
	h := []byte(hashToken(token))
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.refresh() != nil {
		return "", false
	}
	found := -1
	for i, r := range t.tokens {
		if subtle.ConstantTimeCompare([]byte(r.Hash), h) == 1 {
			found = i
		}
	}
	if found < 0 {
		return "", false
	}
	if now := t.now(); now.Sub(t.tokens[found].LastUsed) >= touchEvery {
		// The time is only for the user to see, so a send goes on when it
		// can't be saved. It is held all the same, so that the next try to
		// save it is a minute away too.
		t.tokens[found].LastUsed = now
		_ = t.save(t.tokens)
	}
	return t.tokens[found].Name, true
}
