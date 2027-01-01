package documents

import (
	"cmp"
	"context"
	"errors"
	"io/fs"
	"os"
	"path"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/pkg/sftp"

	"github.com/nearhost/nearhost/internal/remotepath"
)

// sftpFS is the file system of a server, reached through an SFTP client.
type sftpFS struct {
	c *sftp.Client
	// lstat is c's Lstat with mapError's errors. Tests replace it to answer
	// in an order of their own.
	lstat func(name string) (fs.FileInfo, error)
}

// SFTPFS returns the FS that c reaches. Its errors match LocalFS's: a
// missing file is fs.ErrNotExist and a path through a file is ENOTDIR, so
// the handler answers alike for trees on servers and on the laptop. pkg/sftp
// takes no context, so a call whose ctx ends returns ctx's error at once and
// its reply, when it comes, is dropped.
func SFTPFS(c *sftp.Client) FS {
	return sftpFS{c: c, lstat: func(name string) (fs.FileInfo, error) {
		info, err := c.Lstat(name)
		return info, mapError("lstat", name, err)
	}}
}

// RealPath resolves every symlink in p. Servers differ in what their
// realpath does with links (pkg/sftp's server leaves them, and OpenSSH's
// accepts a missing last element), so c.RealPath only makes p absolute, and
// the links are followed here with lstat and readlink, as
// filepath.EvalSymlinks does. The elements of p are looked up at once, so a
// path with no links takes one round trip, not one for each.
func (f sftpFS) RealPath(ctx context.Context, p string) (string, error) {
	return withContext(ctx, func() (string, error) {
		if !path.IsAbs(p) {
			abs, err := f.c.RealPath(p)
			if err != nil {
				return "", mapError("realpath", p, err)
			}
			p = abs
		}
		return resolveLinks(p, f.lstat,
			func(name string) (string, error) {
				dest, err := f.c.ReadLink(name)
				return dest, mapError("readlink", name, err)
			})
	}, nil)
}

// SystemPath is RealPath: SFTP has no call for the path the server's system
// gives.
func (f sftpFS) SystemPath(ctx context.Context, p string) (string, error) { return f.RealPath(ctx, p) }

// Stat returns the file information for p, following symlinks.
func (f sftpFS) Stat(ctx context.Context, p string) (fs.FileInfo, error) {
	return withContext(ctx, func() (fs.FileInfo, error) {
		info, err := f.c.Stat(p)
		return info, mapError("stat", p, err)
	}, nil)
}

// Open opens p below root and checks the opened file is the one at p, so the
// path below root it returns is p's. SFTP has no call that names an open
// file, so after the open every element of p must still be what it names,
// with no symlink, and the file p names must have the open file's
// attributes. Someone who can write in the tree can still beat this by
// swapping a folder back and forth while giving a file in the tree the
// attributes of the one outside; the owner comparison stops another
// account's swap.
//
// A file or folder written to during the check is opened and checked again,
// up to openTries times; ErrChanging is the error when every try saw a
// change. Someone who writes in the tree can cause that change, so one
// request gives them up to openTries opens to beat, where a reload gives
// them as many as they like.
func (f sftpFS) Open(ctx context.Context, root, p string) (File, string, error) {
	rel, ok := Below(root, p)
	if !ok {
		return nil, "", &fs.PathError{Op: "open", Path: p, Err: fs.ErrNotExist}
	}
	r, err := withContext(ctx, func() (File, error) {
		if sftpCheckHook != nil {
			defer sftpCheckHook("end")
		}
		for try := 1; ; try++ {
			// A request that ended during the wait opens nothing more:
			// the select below may pick the timer though ctx is done.
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			file, err := f.c.Open(p)
			if err != nil {
				return nil, mapError("open", p, err)
			}
			info, err := f.compareOpened(file, p)
			if err == nil {
				return sftpFile{newReadAhead(file, info.Size(), file.Close), info}, nil
			}
			file.Close()
			switch {
			case errors.Is(err, errMoved):
				return nil, &fs.PathError{Op: "open", Path: p, Err: fs.ErrNotExist}
			case !errors.Is(err, errChanged):
				return nil, err
			case try == openTries:
				return nil, &fs.PathError{Op: "open", Path: p, Err: ErrChanging}
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(openPause << (try - 1)):
			}
		}
	}, func(r File) { r.Close() })
	if err != nil {
		return nil, "", err
	}
	return r, rel, nil
}

// OpenAt is Open with p's folder as the root, which checks every element of p.
func (f sftpFS) OpenAt(ctx context.Context, p string) (File, error) {
	file, _, err := f.Open(ctx, path.Dir(p), p)
	return file, err
}

// sftpFile is a file open over SFTP, read ahead of its reader, with the
// information compareOpened read from its handle.
type sftpFile struct {
	*readAhead
	info fs.FileInfo
}

// Stat returns the information read when the file was opened, so it takes no
// round trip.
func (f sftpFile) Stat() (fs.FileInfo, error) { return f.info, nil }

// ErrChanging is Open's error for a file on a server whose path kept
// changing: on every try the file, or a folder on the way to it, changed in
// size or modification time while it was checked. Nothing was read. It is
// not fs.ErrNotExist, because the file is there.
//
// Reading a file whole gives it too, for one that became shorter once open.
var ErrChanging = errors.New("the file or a folder above it keeps changing")

// openTries is how many times Open opens and checks a file that changes
// while it is checked, and openPause the wait after the first try, doubled
// after each: 150ms in all. Each try opens the file again, so a try is a
// whole check of its own: a folder swap gets no more time within a try than
// one check gives it, though it gets openTries tries.
const openTries = 5

var openPause = 10 * time.Millisecond

// errMoved and errChanged are what compareOpened finds: the open file isn't
// the one at the path, or it or a folder on the way changed in size or
// modification time, as a file being written does.
var (
	errMoved   = errors.New("the opened file isn't the one at its path")
	errChanged = errors.New("the opened file changed while it was checked")
)

// sftpCheckHook, when set, runs in compareOpened at stage "walk", before the
// path's first look, and "fstat", between the last answer about the file by
// its path and the open file's stat; and at stage "end" when Open's work has
// ended, which may be after Open returned for a request that ended. Tests set
// it to change the tree in those windows.
var sftpCheckHook func(stage string)

// checkPhase is one step of compareOpened. What it looks up is asked for at
// once, and answered in any order.
type checkPhase int

const (
	lookFolders checkPhase = iota // lstat every folder on the path
	lookAll                       // lstat every folder and the file
	statOpened                    // stat the open file
)

// checkPhases are compareOpened's steps. Each starts once the one before has
// all its answers, and that order is what makes the answers within a step
// safe to take in any order. To have the file outside looked up in place of
// the one in the tree, a folder must be a link while the file is looked up,
// and a folder in the looks before and after. So it is swapped after the
// whole first look, and swapped back before the last look of it: the folder
// above it changes between its own first and last looks.
//
// With fewer steps that fails. If the file were in the first look, it could
// be answered through a link swapped back before the folders are. If the
// folders were looked at only once before the last look, a folder could be
// answered before the one above it, with the swap in between, and swapped
// back after the last look at the one above: that one looks the same twice.
// TestNoFewerSwapsBeatTheChecks compares these steps with a walk from the
// root down that asks for one element at a time.
var checkPhases = []checkPhase{lookFolders, lookAll, statOpened, lookFolders}

// compareOpened checks that file, just opened, is the one at p. It goes
// through checkPhases: in every look each element must be what it names, a
// folder up to the last and no symlink, and each folder must have the
// attributes the first look gave; and the open file must have those of the
// last element. It returns the open file's information, or errMoved,
// errChanged, or the server's error: when several elements fail in one look,
// what the first from the root down gives.
func (f sftpFS) compareOpened(file *sftp.File, p string) (fs.FileInfo, error) {
	if sftpCheckHook != nil {
		sftpCheckHook("walk")
	}
	names := prefixes("/", strings.Split(strings.Trim(path.Clean(p), "/"), "/"))
	last := len(names) - 1
	first := make([]fs.FileInfo, last) // the folders, as first seen
	var byPath, opened fs.FileInfo     // the file
	var changed error                  // errChanged once something has
	for _, phase := range checkPhases {
		if phase == statOpened {
			if sftpCheckHook != nil {
				sftpCheckHook("fstat")
			}
			var err error
			if opened, err = file.Stat(); err != nil {
				return nil, mapError("fstat", p, err)
			}
			// Windows' SFTP server gives an open file's permissions
			// otherwise than the same file's by path, so on a drive only
			// the type is compared. On a drive a file replaced by another
			// of the same type, size and modification time therefore goes
			// unseen: SFTP gives no file identity to compare.
			switch err := compareAttributes(opened, byPath, remotepath.Drive(p) != ""); err {
			case errMoved:
				return nil, err
			case errChanged:
				changed = err
			}
			continue
		}
		asked := names
		if phase == lookFolders {
			asked = names[:last]
		}
		for i, l := range lookUp(asked, f.lstat) {
			if errors.Is(l.err, fs.ErrNotExist) {
				return nil, errMoved
			} else if l.err != nil {
				return nil, l.err
			}
			if l.info.Mode()&fs.ModeSymlink != 0 || (i < last && !l.info.IsDir()) {
				return nil, errMoved
			}
			switch {
			case i == last:
				byPath = l.info
				continue
			case first[i] == nil:
				first[i] = l.info
				continue
			}
			// All of a folder's attributes are read by path, which
			// Windows' SFTP server gives alike: they are compared in full.
			switch err := compareAttributes(first[i], l.info, false); err {
			case errMoved:
				return nil, err
			case errChanged:
				changed = err
			}
		}
	}
	if changed != nil {
		return nil, changed
	}
	return opened, nil
}

// maxLookups is how many of one path's elements are asked for at once. A path
// may have hundreds.
const maxLookups = 32

// looked is lstat's answer for one path.
type looked struct {
	info fs.FileInfo
	err  error
}

// lookUp calls lstat for each of names, up to maxLookups at once, and returns
// the answers in names' order once it has them all.
func lookUp(names []string, lstat func(string) (fs.FileInfo, error)) []looked {
	answers := make([]looked, len(names))
	var next atomic.Int64
	var wg sync.WaitGroup
	for range min(len(names), maxLookups) {
		wg.Go(func() {
			for i := next.Add(1) - 1; i < int64(len(names)); i = next.Add(1) - 1 {
				answers[i].info, answers[i].err = lstat(names[i])
			}
		})
	}
	wg.Wait()
	return answers
}

// prefixes returns the path of each of elems, from base down: /a, /a/b and
// /a/b/c for a, b and c from /. It leaves out empty and "." elements, as a
// walk does, and stops at a "..", which after a link leads elsewhere than the
// path as written says.
func prefixes(base string, elems []string) []string {
	var names []string
	for _, elem := range elems {
		switch elem {
		case "", ".":
			continue
		case "..":
			return names
		}
		base = path.Join(base, elem)
		names = append(names, base)
	}
	return names
}

// compareAttributes compares a and b, from SFTP, which gives no inode number
// to compare: errMoved when their type, permissions or owner differ, and
// errChanged when only their size or modification time does. On a drive,
// a Windows server's, only the type of the two is compared: its SFTP server
// gives an open file's permissions otherwise than the file's by path.
func compareAttributes(a, b fs.FileInfo, drive bool) error {
	sa, aok := a.Sys().(*sftp.FileStat)
	sb, bok := b.Sys().(*sftp.FileStat)
	modeA, modeB := a.Mode(), b.Mode()
	if drive {
		modeA, modeB = modeA.Type(), modeB.Type()
	}
	if modeA != modeB || (aok && bok && (sa.UID != sb.UID || sa.GID != sb.GID)) {
		return errMoved
	}
	if a.Size() != b.Size() || !a.ModTime().Equal(b.ModTime()) {
		return errChanged
	}
	return nil
}

// Home returns the server's working folder, where an SFTP session starts:
// the user's home.
func (f sftpFS) Home(ctx context.Context) (string, error) {
	return withContext(ctx, func() (string, error) {
		home, err := f.c.Getwd()
		return home, mapError("getwd", ".", err)
	}, nil)
}

// withContext runs call and returns what it does, or ctx's error as soon as
// ctx ends. A result that comes after that is passed to discard, when it is
// set, so nothing opened is left behind.
func withContext[T any](ctx context.Context, call func() (T, error), discard func(T)) (T, error) {
	var zero T
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	type result struct {
		v   T
		err error
	}
	done := make(chan result, 1)
	go func() {
		v, err := call()
		done <- result{v, err}
	}()
	select {
	case r := <-done:
		return r.v, r.err
	case <-ctx.Done():
		go func() {
			if r := <-done; r.err == nil && discard != nil {
				discard(r.v)
			}
		}()
		return zero, ctx.Err()
	}
}

// mapError gives err, from op on p, the error LocalFS would: fs.ErrNotExist
// for a missing file, whether the client says so with os.ErrNotExist or
// with a raw SSH_FX_NO_SUCH_FILE status. Other errors are kept.
func mapError(op, p string, err error) error {
	if err == nil {
		return nil
	}
	var se *sftp.StatusError
	if errors.Is(err, os.ErrNotExist) || (errors.As(err, &se) && se.Code == sshFxNoSuchFile) {
		return &fs.PathError{Op: op, Path: p, Err: fs.ErrNotExist}
	}
	return err
}

// SFTP's status codes for a missing file, and for a client with no
// connection or one that lost it.
const (
	sshFxNoSuchFile     = 2
	sshFxNoConnection   = 6
	sshFxConnectionLost = 7
)

// driveLink is dest, the target of the link at next on a Windows server,
// with slash separators, or an error for a drive-relative target such as
// C:x.
func driveLink(next, dest string) (string, error) {
	if len(dest) >= 2 && dest[1] == ':' && (len(dest) == 2 || remotepath.Drive(dest) == "") {
		return "", &fs.PathError{Op: "realpath", Path: next, Err: errors.New("the link's target " + dest + " is a drive-relative path, which isn't supported")}
	}
	return strings.ReplaceAll(dest, `\`, "/"), nil
}

// splitDrive splits the absolute path p into its drive, "/C:" on a Windows
// server or "" elsewhere, and the rest.
func splitDrive(p string) (vol, rest string) {
	if d := remotepath.Drive(p); d != "" && strings.HasPrefix(p, "/") {
		return "/" + d, p[len("/C:"):]
	}
	return "", p
}

// maxLinks is how many symlinks one path may pass through, as many as
// filepath.EvalSymlinks follows for LocalFS.
const maxLinks = 255

// resolveLinks is evalLinks with every element of p, as written, looked up at
// once beforehand. The walk is given one of those answers, an error too, only
// while it asks for the same paths in the same order, so an error for an
// element it never reaches counts for nothing. From the first link or ".." on,
// where the path is no longer as written, it asks lstat itself.
//
// The answers may be from moments in any order, unlike a walk's. That is safe
// because the result is only a path: Open checks every element of it again.
func resolveLinks(p string, lstat func(string) (fs.FileInfo, error), readlink func(string) (string, error)) (string, error) {
	vol, rest := splitDrive(p)
	names := prefixes(cmp.Or(vol, "/"), strings.Split(rest, "/"))
	answers := lookUp(names, lstat)
	return evalLinks(p,
		func(name string) (fs.FileInfo, error) {
			if len(names) == 0 || names[0] != name {
				names = nil
				return lstat(name)
			}
			a := answers[0]
			names, answers = names[1:], answers[1:]
			return a.info, a.err
		},
		func(name string) (string, error) {
			names = nil
			return readlink(name)
		})
}

// evalLinks resolves every symlink in the absolute slash-separated path p
// with lstat and readlink, as filepath.EvalSymlinks does on disk. Every
// element must exist: a missing one gives lstat's error. A file with more of
// the path after it gives ENOTDIR here, without asking the server, because
// servers report that as different statuses. A ".." steps back from the
// path resolved so far.
//
// A Windows server's path starts with its drive (/C:/x). The walk keeps to
// the drive: ".." stops at its root, a link to a slash path lands on the
// same drive, and a link to a drive path, written C:\x, C:/x or /C:/x, moves
// the walk to that drive. A link to a drive-relative path (C:x, from the
// drive's current folder) is an error, as where it leads depends on the
// process.
func evalLinks(p string, lstat func(string) (fs.FileInfo, error), readlink func(string) (string, error)) (string, error) {
	vol, p := splitDrive(p)
	resolved := cmp.Or(vol, "/")
	rest := strings.Split(p, "/")
	for links := 0; len(rest) > 0; {
		elem := rest[0]
		rest = rest[1:]
		switch elem {
		case "", ".":
			continue
		case "..":
			if resolved != vol {
				resolved = path.Dir(resolved)
			}
			continue
		}
		next := path.Join(resolved, elem)
		info, err := lstat(next)
		if err != nil {
			return "", err
		}
		if info.Mode()&fs.ModeSymlink == 0 {
			if !info.IsDir() && len(rest) > 0 {
				return "", &fs.PathError{Op: "realpath", Path: p, Err: syscall.ENOTDIR}
			}
			resolved = next
			continue
		}
		if links++; links > maxLinks {
			return "", &fs.PathError{Op: "realpath", Path: p, Err: syscall.ELOOP}
		}
		dest, err := readlink(next)
		if err != nil {
			return "", err
		}
		if vol != "" {
			if dest, err = driveLink(next, dest); err != nil {
				return "", err
			}
			if d := remotepath.Drive(dest); d != "" {
				vol, dest = "/"+d, dest[strings.Index(dest, ":")+1:]
				resolved = vol
			}
		}
		if path.IsAbs(dest) {
			resolved = cmp.Or(vol, "/")
		}
		rest = append(strings.Split(dest, "/"), rest...)
	}
	return resolved, nil
}
