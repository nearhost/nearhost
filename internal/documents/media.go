package documents

import (
	"fmt"
	"path"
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
// FS.SystemPath gives it, absolute and in slash form: a file whose path
// resolves elsewhere later isn't served.
type MediaFile struct {
	Name    string // the base name in the address and on the page
	Caption string
	Kind    MediaKind
	Path    string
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

// RequesterUnknown is the requester a tool that can't tell what it is
// sends. Any tool can be the one behind it, so what is allowed for it once
// isn't used again.
const RequesterUnknown = "agent"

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
// order, and keeps its ID; any other gets a fresh one, and so does each of
// RequesterUnknown's. c's own ID and Opened aren't used.
func (t *Collections) Add(c Collection) Collection {
	c = c.clone()
	t.mu.Lock()
	defer t.mu.Unlock()
	if served, ok := t.find(c.Server, c.Requester, c.paths()); ok {
		c.ID = served.ID
	} else {
		c.ID = newID()
	}
	c.Opened = t.now()
	t.byID[c.ID] = c
	return c.clone()
}

// find returns the collection of exactly the files at paths, in any order,
// that requester shows from server; none for RequesterUnknown. The caller
// holds mu.
func (t *Collections) find(server, requester string, paths []string) (Collection, bool) {
	if requester == RequesterUnknown {
		return Collection{}, false
	}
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
// exactly the files at paths, in any order. It finds none of
// RequesterUnknown's, which are looked up by ID alone.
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

// touchGap is the least time between two moves of a collection's Opened by
// Touch. Each has the web app load the pictures again, on phones too, and an
// agent may show the same files over and over.
const touchGap = time.Second

// Touch marks the collection with the given ID as opened now, as Add does for
// one shown again, unless it was opened less than touchGap ago. It reports
// whether the collection is served, and whether its Opened moved.
func (t *Collections) Touch(id string) (served, moved bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	c, ok := t.byID[id]
	now := t.now()
	if !ok || now.Sub(c.Opened) < touchGap {
		return ok, false
	}
	c.Opened = now
	t.byID[id] = c
	return true, true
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

// Remove stops serving the collection with the given ID and reports whether
// it was served.
func (t *Collections) Remove(id string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	_, ok := t.byID[id]
	delete(t.byID, id)
	return ok
}

// Prune removes the collections whose server is not in servers and returns
// how many it removed.
func (t *Collections) Prune(servers []string) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	n := 0
	for id, c := range t.byID {
		if !slices.Contains(servers, c.Server) {
			delete(t.byID, id)
			n++
		}
	}
	return n
}

// MediaURL returns the link of the collection with the given ID, which leads
// to its page in the app: base + "/d/" + id + "/".
func MediaURL(base, id string) string {
	return base + "/d/" + id + "/"
}
