package documents

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

// MediaKind is how a media file is shown.
type MediaKind string

// The kinds of media.
const (
	KindImage MediaKind = "image"
	KindVideo MediaKind = "video"
	KindAudio MediaKind = "audio"
)

// MediaKindOf is the kind of the file at p by its extension, in any case; ok
// is false when it is none Nearhost shows. The media extensions are those of
// assetTypes with an image, video or audio type. As with IsDocument, the
// extension alone, ".png", names no media.
func MediaKindOf(p string) (kind MediaKind, ok bool) {
	ext := path.Ext(p)
	if path.Base(p) == ext {
		return "", false
	}
	main, _, _ := strings.Cut(assetTypes[strings.ToLower(ext)], "/")
	switch k := MediaKind(main); k {
	case KindImage, KindVideo, KindAudio:
		return k, true
	}
	return "", false
}

// MediaFile is one file of a collection. Path is resolved, as the server's
// FS.RealPath gives it, absolute and in slash form: a file whose path
// resolves elsewhere later isn't served.
type MediaFile struct {
	Name    string // the base name in the address and on the page
	Caption string
	Kind    MediaKind
	Path    string
	// folder is the path the laptop's system gave for the file's folder,
	// opened when the file was approved, as a tree's RootHandle is for its
	// root (see folderHandle). Collections.Add sets it, never a caller.
	folder string
}

// swappedFolder is folderHandle's answer for a folder that isn't the one at
// its path. It is no absolute path, so no folder opened later has it, and the
// file isn't served.
const swappedFolder = "swapped"

// folderHandle returns the path the system gives for the folder of the file
// at p on the laptop, or "" when the folder can't be opened or named. The
// folder must be at its path when it is opened: a symlink put there before the
// user's answer would otherwise be what the file is bound to. That gives
// swappedFolder.
func folderHandle(p string) string {
	dir := folderOf(p)
	d, err := os.Open(dir)
	if err != nil {
		return ""
	}
	defer d.Close()
	handle, err := openedPath(d)
	if err != nil {
		return ""
	}
	if !sameFileAt(d, filepath.Clean(dir)) {
		return swappedFolder
	}
	return handle
}

// folderOf returns the folder of the file at p with a trailing slash. So
// C:/a.png is in C:/, not in C:, which Windows takes as the drive's current
// folder, and opening it fails at once when a pipe is in its place.
func folderOf(p string) string {
	dir := path.Dir(p)
	if strings.HasSuffix(dir, "/") {
		return dir
	}
	return dir + "/"
}

// Collection is a set of media files on a server that an agent, Requester,
// was allowed to show. Nearhost serves those files and nothing else of their
// folders. Files are in the agent's order.
type Collection struct {
	ID, Server, Requester, Title string
	Files                        []MediaFile
	Opened                       time.Time
}

// Name is the title, or the first file's name with "and N more".
func (c Collection) Name() string {
	names := make([]string, len(c.Files))
	for i, f := range c.Files {
		names[i] = f.Name
	}
	return MediaName(c.Title, names)
}

// MediaName is what files with these names are called together: title, or the
// first name with "and N more" when there is no title.
func MediaName(title string, names []string) string {
	switch {
	case title != "" || len(names) == 0:
		return title
	case len(names) == 1:
		return names[0]
	}
	return fmt.Sprintf("%s and %d more", names[0], len(names)-1)
}

// paths returns the paths of c's files.
func (c Collection) paths() []string {
	paths := make([]string, len(c.Files))
	for i, f := range c.Files {
		paths[i] = f.Path
	}
	return paths
}

// clone returns a copy of c that shares no memory with it.
func (c Collection) clone() Collection {
	c.Files = slices.Clone(c.Files)
	return c
}

// Collections holds the collections being served. It is safe for concurrent
// use, and the zero value is not usable: make one with NewCollections.
type Collections struct {
	now  func() time.Time
	mu   sync.Mutex
	byID map[string]Collection
}

// NewCollections returns an empty table that takes the time from now.
func NewCollections(now func() time.Time) *Collections {
	return &Collections{now: now, byID: map[string]Collection{}}
}

// Add serves c's files and returns the collection as served. The same server,
// requester and set of paths as one served already updates that one, in c's
// order, and keeps its ID; any other gets a fresh one. c's own ID and Opened
// aren't used.
//
// Files on the laptop are bound to their folders as they are now
// (folderHandle). The same set again keeps the folders it was first approved
// with: Add can't tell whether the user has just answered or nobody was asked,
// and an agent that shows the set again mustn't move it to another folder.
// Only a file that got no folder the first time, because it couldn't be read
// or was swapped, takes the one there now.
func (t *Collections) Add(c Collection) Collection {
	c = c.clone()
	for i := range c.Files {
		c.Files[i].folder = ""
		if c.Server == LocalServer {
			c.Files[i].folder = folderHandle(c.Files[i].Path)
		}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if served, ok := t.find(c.Server, c.Requester, c.paths()); ok {
		c.ID = served.ID
		folders := map[string]string{}
		for _, f := range served.Files {
			folders[f.Path] = f.folder
		}
		for i, f := range c.Files {
			if first := folders[f.Path]; first != "" && first != swappedFolder {
				c.Files[i].folder = first
			}
		}
	} else {
		c.ID = newID()
	}
	c.Opened = t.now()
	t.byID[c.ID] = c
	return c.clone()
}

// find returns the collection of exactly the files at paths, in any order,
// that requester shows from server. The caller holds mu.
func (t *Collections) find(server, requester string, paths []string) (Collection, bool) {
	want := pathSet(paths)
	for _, c := range t.byID {
		if c.Server == server && c.Requester == requester && slices.Equal(pathSet(c.paths()), want) {
			return c, true
		}
	}
	return Collection{}, false
}

// pathSet returns paths sorted, each once. Paths are compared as they are, so
// two spellings of one file are two paths, and a set asked for in another
// spelling is another set.
func pathSet(paths []string) []string {
	return slices.Compact(slices.Sorted(slices.Values(paths)))
}

// Find returns a copy of the collection that requester shows from server of
// exactly the files at paths, in any order.
func (t *Collections) Find(server, requester string, paths []string) (Collection, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	c, ok := t.find(server, requester, paths)
	return c.clone(), ok
}

// Get returns a copy of the collection with the given ID.
func (t *Collections) Get(id string) (Collection, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	c, ok := t.byID[id]
	return c.clone(), ok
}

// List returns copies of the collections on server, newest Opened first. An
// empty server lists every server's.
func (t *Collections) List(server string) []Collection {
	t.mu.Lock()
	defer t.mu.Unlock()
	var out []Collection
	for _, c := range t.byID {
		if server == "" || c.Server == server {
			out = append(out, c.clone())
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].Opened.Equal(out[j].Opened) {
			return out[i].Opened.After(out[j].Opened)
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// Remove stops serving the collection with the given ID.
func (t *Collections) Remove(id string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.byID, id)
}

// Prune removes the collections whose server is not in servers.
func (t *Collections) Prune(servers []string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for id, c := range t.byID {
		if !slices.Contains(servers, c.Server) {
			delete(t.byID, id)
		}
	}
}

// MediaURL returns the link of the collection with the given ID, which leads
// to its page in the app: base + "/d/" + id + "/".
func MediaURL(base, id string) string {
	return base + "/d/" + id + "/"
}
