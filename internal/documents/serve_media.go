package documents

import (
	"errors"
	"io/fs"
	"net/http"
	"path"
	"runtime"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/text/unicode/norm"
)

// The policies of a collection's files, for one opened by itself. An SVG is a
// document, so it is sandboxed, runs no scripts and loads nothing. Any other
// file is shown in a page the browser makes for it, which loads the file from
// its own address: Chrome plays no video in a sandbox.
const (
	mediaCSP = "default-src 'none'; img-src 'self'; media-src 'self'; style-src 'unsafe-inline'"
	svgCSP   = "sandbox; default-src 'none'; style-src 'unsafe-inline'; img-src data:"
)

// serveCollection answers for the collection c: its link leads to its page in
// the app, and each of its files is at its number, from 1, and its name.
// Anything else is a plain 404. segs and slash are splitPath's.
func (h *handler) serveCollection(w http.ResponseWriter, r *http.Request, c Collection, segs []string, slash bool) {
	if segs == nil {
		redirectToApp(w, c.ID)
		return
	}
	f, ok := c.fileAt(segs)
	if !ok || slash {
		notFound(w, r)
		return
	}
	if err := h.serveMedia(w, r, c.Server, f); err != nil {
		failed(w, r, c.Server, f.Path, err)
	}
}

// fileAt returns the file that segs, the path below c's link, names: its
// number as strconv.Itoa writes it, and its name exactly.
func (c Collection) fileAt(segs []string) (MediaFile, bool) {
	if len(segs) != 2 {
		return MediaFile{}, false
	}
	n, err := strconv.Atoi(segs[0])
	if err != nil || strconv.Itoa(n) != segs[0] || n < 1 || n > len(c.Files) {
		return MediaFile{}, false
	}
	f := c.Files[n-1]
	return f, f.Name == segs[1]
}

// redirectToApp sends the link of the collection id, which is being served,
// to its page in the app. The app needs the page cookie, so a writer that
// gives it is told that this 302 may (Allow302). No other answer below /d/
// calls that.
func redirectToApp(w http.ResponseWriter, id string) {
	to := w
	if hw, ok := w.(headWriter); ok {
		to = hw.ResponseWriter
	}
	if a, ok := to.(interface{ Allow302() }); ok {
		a.Allow302()
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Location", "/files/m/"+id)
	w.WriteHeader(http.StatusFound)
}

// serveMedia sends f, a file of a collection on server. It is bound to the
// path that was approved: one that resolves elsewhere now, isn't a regular
// file or isn't media is missing, whatever is there. It writes nothing when
// it returns an error, so the caller can send the right page.
func (h *handler) serveMedia(w http.ResponseWriter, r *http.Request, server string, f MediaFile) error {
	ctx := r.Context()
	fsys, err := h.open(ctx, server)
	if err != nil {
		return err
	}
	real, err := fsys.RealPath(ctx, f.Path)
	if errors.Is(err, syscall.ENOTDIR) {
		return fs.ErrNotExist
	}
	if err != nil {
		return err
	}
	if path.Clean(real) != path.Clean(f.Path) {
		return fs.ErrNotExist
	}
	info, err := fsys.Stat(ctx, real)
	if err != nil {
		return err
	}
	if _, ok := MediaKindOf(real); !ok || !info.Mode().IsRegular() {
		return fs.ErrNotExist
	}
	if beforeOpen != nil {
		beforeOpen(real)
	}
	// The file or its folder may have been swapped since the checks above, so
	// they are applied again to the file Open opened. On the laptop Open names
	// it from the open file and refuses one outside the folder the file was
	// approved in. On a server, and where the system can't name a file or the
	// folder couldn't be opened, the name is only real's, and Open has checked
	// that the file at real is the one it opened.
	file, opened, err := fsys.Open(ctx, folderOf(real), f.folder, real)
	if err != nil {
		return err
	}
	defer file.Close()
	if !sameName(runtime.GOOS, opened, path.Base(real)) {
		return fs.ErrNotExist
	}
	if info, err = file.Stat(); err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fs.ErrNotExist
	}
	ext, csp := strings.ToLower(path.Ext(opened)), mediaCSP
	if ext == ".svg" {
		csp = svgCSP
	}
	return streamCSP(w, r, file, assetTypes[ext], csp)
}

// sameName reports whether opened, the name goos gives for an open file, is
// that of the file approved as name. The system gives the name as stored, and
// macOS and Windows open a file by it in another case, and macOS in another
// Unicode form, so there those are the same name. On a macOS volume that tells
// case apart, two files in one folder may pass for each other here.
func sameName(goos, opened, name string) bool {
	switch goos {
	case "windows":
		return strings.EqualFold(opened, name)
	case "darwin":
		return strings.EqualFold(norm.NFC.String(opened), norm.NFC.String(name))
	}
	return opened == name
}
