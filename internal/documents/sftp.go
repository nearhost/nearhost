package documents

import (
	"cmp"
	"context"
	"errors"
	"io/fs"
	"os"
	"path"
	"strings"
	"syscall"
	"time"

	"github.com/pkg/sftp"

	"github.com/nearhost/nearhost/internal/remotepath"
)

// sftpFS is the file system of a server, reached through an SFTP client.
type sftpFS struct{ c *sftp.Client }

// SFTPFS returns the FS that c reaches. Its errors match LocalFS's: a
// missing file is fs.ErrNotExist and a path through a file is ENOTDIR, so
// the handler answers alike for trees on servers and on the laptop. pkg/sftp
// takes no context, so a call whose ctx ends returns ctx's error at once and
// its reply, when it comes, is dropped.
func SFTPFS(c *sftp.Client) FS { return sftpFS{c: c} }

// RealPath resolves every symlink in p. Servers differ in what their
// realpath does with links (pkg/sftp's server leaves them, and OpenSSH's
// accepts a missing last element), so c.RealPath only makes p absolute, and
// the links are followed here with lstat and readlink, as
// filepath.EvalSymlinks does.
func (f sftpFS) RealPath(ctx context.Context, p string) (string, error) {
	return withContext(ctx, func() (string, error) {
		if !path.IsAbs(p) {
			abs, err := f.c.RealPath(p)
			if err != nil {
				return "", mapError("realpath", p, err)
			}
			p = abs
		}
		return evalLinks(p,
			func(name string) (fs.FileInfo, error) {
				info, err := f.c.Lstat(name)
				return info, mapError("lstat", name, err)
			},
			func(name string) (string, error) {
				dest, err := f.c.ReadLink(name)
				return dest, mapError("readlink", name, err)
			})
	}, nil)
}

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
// account's swap. A tree on a server has no RootHandle, so rootHandle is
// not used.
//
// A file or folder written to during the check is opened and checked again,
// up to openTries times; ErrChanging is the error when every try saw a
// change. Someone who writes in the tree can cause that change, so one
// request gives them up to openTries opens to beat, where a reload gives
// them as many as they like.
func (f sftpFS) Open(ctx context.Context, root, _, p string) (File, string, error) {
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
// path is walked, and "fstat", between the walk's last lstat and the open
// file's stat; and at stage "end" when Open's work has ended, which may be
// after Open returned for a request that ended. Tests set it to change the
// tree in those windows.
var sftpCheckHook func(stage string)

// compareOpened walks p with lstat, requiring each element to be what it
// names, a folder up to the last and no symlink; then stats the open file at
// once and compares it with the last element; then lstats each folder again
// and compares it with what the walk saw. It returns the open file's
// information, or errMoved, errChanged, or the server's error.
func (f sftpFS) compareOpened(file *sftp.File, p string) (fs.FileInfo, error) {
	if sftpCheckHook != nil {
		sftpCheckHook("walk")
	}
	type seen struct {
		name string
		info fs.FileInfo
	}
	var folders []seen
	var last fs.FileInfo
	name := "/"
	elems := strings.Split(strings.Trim(path.Clean(p), "/"), "/")
	for i, elem := range elems {
		name = path.Join(name, elem)
		info, err := f.c.Lstat(name)
		if err = mapError("lstat", name, err); errors.Is(err, fs.ErrNotExist) {
			return nil, errMoved
		} else if err != nil {
			return nil, err
		}
		if info.Mode()&fs.ModeSymlink != 0 || (i < len(elems)-1 && !info.IsDir()) {
			return nil, errMoved
		}
		if i < len(elems)-1 {
			folders = append(folders, seen{name, info})
		}
		last = info
	}
	if sftpCheckHook != nil {
		sftpCheckHook("fstat")
	}
	opened, err := file.Stat()
	if err != nil {
		return nil, mapError("fstat", p, err)
	}
	// Windows' SFTP server gives an open file's permissions otherwise than
	// the same file's by path, so on a drive only the type is compared. On a
	// drive a file replaced by another of the same type, size and
	// modification time therefore goes unseen: SFTP gives no file identity
	// to compare.
	drive := remotepath.Drive(p) != ""
	result := compareAttributes(opened, last, drive)
	if result == errMoved {
		return nil, result
	}
	for _, d := range folders {
		info, err := f.c.Lstat(d.name)
		if err = mapError("lstat", d.name, err); errors.Is(err, fs.ErrNotExist) {
			return nil, errMoved
		} else if err != nil {
			return nil, err
		}
		// Both of a folder's attributes are read by path, which Windows'
		// SFTP server gives alike: they are compared in full.
		switch m := compareAttributes(d.info, info, false); m {
		case errMoved:
			return nil, m
		case errChanged:
			result = m
		}
	}
	if result != nil {
		return nil, result
	}
	return opened, nil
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

// maxLinks is how many symlinks one path may pass through, as many as
// filepath.EvalSymlinks follows for LocalFS.
const maxLinks = 255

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
	// vol is "/C:" on a Windows server's drive, or "" for a walk from "/".
	vol := ""
	if d := remotepath.Drive(p); d != "" && strings.HasPrefix(p, "/") {
		vol, p = "/"+d, p[len("/C:"):]
	}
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
