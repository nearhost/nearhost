// Package link is a core's link to one other core: what it keeps of it
// (link.json) and the calls it makes to it.
package link

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"time"

	"github.com/nearhost/nearhost/internal/config"
	"github.com/nearhost/nearhost/internal/report"
)

// Peer is the other core, as this one knows it. The tokens are secrets: they
// must not reach an error or a log.
type Peer struct {
	Core    string    `json:"core"` // its config.InstallID
	Machine string    `json:"machine"`
	URL     string    `json:"url"`            // https://nearhost.<domain>[:port]
	RootPEM string    `json:"root,omitempty"` // "" for system roots
	Token   string    `json:"token"`          // for calling it
	Accepts string    `json:"accepts"`        // SHA-256 of the token it calls with
	Joined  bool      `json:"joined"`         // this core joined the other, and took its push key
	Linked  time.Time `json:"linked"`
	Digest  string    `json:"digest,omitempty"` // of its State last applied
	// Unwatched is whether this core's user isn't told when the other can't be
	// reached. Each core has its own.
	Unwatched bool  `json:"unwatched,omitempty"`
	Watch     Watch `json:"watch,omitzero"`
	// Tell is the ID of the notification that the other core joined this one,
	// until the history is known to have it. Then it is "".
	Tell string `json:"tell,omitempty"`

	// The rest is from that State, and saved with its digest: names translate
	// with the other core down too.
	Machines []Machine `json:"machines,omitempty"`
	PushKey  string    `json:"push_key,omitempty"` // the public one
	Named    string    `json:"named,omitempty"`    // what its names were translated to: see Service.namedBy
}

// Watch is what a core that starts again must still know of how the other one
// went: see watch.go.
type Watch struct {
	Alert   string    `json:"alert,omitempty"`    // the ID of what told the user that it can't be reached, until they are told that it can again
	Left    time.Time `json:"left,omitzero"`      // when it said that it was leaving; zero once it has come back
	ForGood bool      `json:"for_good,omitempty"` // it was stopped, and not for a restart
	Run     string    `json:"run,omitempty"`      // which of its runs said so
}

// File is link.json. Its methods are safe for concurrent use.
type File struct {
	path  string
	mu    sync.Mutex
	write func(path string, data []byte) error // config.WritePrivate; tests stand in one that fails
}

// OpenFile returns the link file at path. Nothing is read or made until it is
// used.
func OpenFile(path string) *File { return &File{path: path, write: config.WritePrivate} }

// Peer returns the other core, and false when this core is linked to none. A
// file that can't be read or understood is an error with the code link.file,
// never taken for no link, and is left as it is. One without the other core's
// ID, address and token is such a file.
func (f *File) Peer() (Peer, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	data, err := f.read()
	return f.parse(data, err)
}

// Read is File.Peer for the file at path, and changes nothing, unlike a File,
// which makes it private. It is for reading while no core runs.
func Read(path string) (Peer, bool, error) {
	data, err := os.ReadFile(path)
	return OpenFile(path).parse(data, err)
}

// FileProblem is the error for a link file at path that can't be used, for a
// command that only a core told so.
func FileProblem(path string) *report.Message { return OpenFile(path).damaged() }

// parse is what Peer returns for what reading the file gave: data, or err.
func (f *File) parse(data []byte, err error) (Peer, bool, error) {
	if errors.Is(err, fs.ErrNotExist) {
		return Peer{}, false, nil
	}
	if err != nil {
		return Peer{}, false, f.damaged().Wrap(err)
	}
	var p Peer
	// Why it can't be parsed is left out: that may quote the file.
	if json.Unmarshal(data, &p) != nil || !p.whole() {
		return Peer{}, false, f.damaged()
	}
	return p, true, nil
}

// whole reports whether p has what no link does without: the other core's ID,
// address and token.
func (p Peer) whole() bool { return p.Core != "" && p.URL != "" && p.Token != "" }

// read returns what the file holds, having taken away others' access to it.
// On Windows modes mean nothing.
func (f *File) read() ([]byte, error) {
	info, err := os.Stat(f.path)
	if err != nil {
		return nil, err
	}
	if runtime.GOOS != "windows" && info.Mode().IsRegular() && info.Mode().Perm()&0o077 != 0 {
		if err := os.Chmod(f.path, 0o600); err != nil {
			return nil, err
		}
	}
	return os.ReadFile(f.path)
}

// damaged is the error for a file that can't be used.
func (f *File) damaged() *report.Message {
	return report.Errorf(report.LinkFile, "Nearhost could not read or understand %s, which holds the link to another core.", f.path).
		Then("Repair the file.").
		Step("Or end the link, then link the two cores again:", "nearhost unlink")
}

// Save keeps p as the other core, in place of any before it. The file is left
// readable by its user alone. A p without the other core's ID, address and
// token is refused, and the file is left as it is.
func (f *File) Save(p Peer) error {
	if !p.whole() {
		return errors.New("a link needs the other core's ID, address and token")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	data, err := json.Marshal(p)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(f.path), 0o700); err != nil {
		return err
	}
	return f.write(f.path, append(data, '\n'))
}

// removeFile is os.Remove; tests stand in one that fails.
var removeFile = os.Remove

// Clear forgets the other core, whether or not its file can be understood.
func (f *File) Clear() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := removeFile(f.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}
