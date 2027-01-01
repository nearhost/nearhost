package agentapi

import (
	"path"
	"strings"

	"github.com/nearhost/nearhost/internal/config"
)

const (
	networkPath = ` is a network path: network paths (\\server\share) aren't supported yet`
	devicePath  = ` is a Windows device path (\\.\ or \\?\); send the plain C:\… form`
)

// shownPath returns the path to look for the document or media file v by, or
// for a document's root, in slash form, or why it can't be the field called
// name. Nothing is to change the path after this: what is judged is what is
// opened. On a Windows laptop that matters most, as opening a network path signs
// the user in to a host the agent chose, before anyone is asked.
func (s *Server) shownPath(origin, name, v string) (p, problem string) {
	v = serverPath(origin, plainDrivePath(v))
	return docPath(s.windows && origin == config.LocalServer, name, v)
}

// docPath is shownPath for a path that serverPath has been over. windows is
// whether it is opened by Windows' rules, on this machine.
func docPath(windows bool, name, v string) (p, problem string) {
	if !windows {
		if problem := badDocPath(name, v); problem != "" {
			return "", problem
		}
		return path.Clean(v), ""
	}
	v = plainDrivePath(v)
	if problem := badDocText(name, v); problem != "" {
		return "", problem
	}
	return windowsPath(name, v)
}

// windowsPath returns v, the absolute path called name, cleaned and in slash
// form, or why this Windows machine must not open it. What it returns is the
// path to open, as it is or with its slashes turned again.
func windowsPath(name, v string) (p, problem string) {
	rest := strings.ReplaceAll(v, `\`, "/")
	drive := ""
	if len(rest) > 2 && rest[1] == ':' && rest[2] == '/' && isLetter(rest[0]) {
		drive, rest = rest[:2], rest[2:]
	}
	// After a drive, whatever follows is on that drive, and cleaned it can't
	// climb above it.
	if problem := hiddenNetworkPath(rest); drive == "" && problem != "" {
		return "", name + problem
	}
	if !strings.HasPrefix(rest, "/") {
		return "", notAbsolute(name, v)
	}
	// A rooted clean path starts with one slash, so with or without a drive
	// it names no host. \??\ is the one other way to a device.
	rest = path.Clean(rest)
	if drive == "" && hasPrefixFold(rest+"/", "/??/") {
		if hasPrefixFold(rest, "/??/UNC/") {
			return "", name + networkPath
		}
		return "", name + devicePath
	}
	p = drive + rest
	if problem := windowsPathProblem(name, p); problem != "" {
		return "", problem
	}
	return p, ""
}

// projectPath is the path v, the field called name of a request from origin
// about a project, or why it can't be one. On a Windows laptop it is judged as
// shownPath's is, as the doctor opens the folder with nobody asked. What was
// refused before that still is: the long form of a drive path, and a path with
// no drive that starts with one backslash.
//
// Any other path keeps the form it came in, and has no limit to its length.
// //srv/app from a server is a slash path there, not a share of this laptop's.
func (s *Server) projectPath(origin, name, v string) (p, problem string) {
	v = serverPath(origin, v)
	if !s.windows || origin != config.LocalServer {
		return v, badPath(origin, name, v)
	}
	p, problem = windowsPath(name, v)
	if problem == "" && strings.HasPrefix(p, "/") && !strings.HasPrefix(v, "/") {
		return "", notAbsolute(name, v)
	}
	return p, problem
}

// hiddenNetworkPath is why rest, the slash form of a path with no drive, is
// refused: two slashes at its start, or after folders that cancel out, as in
// /x/..//host/share. Cleaned by other rules than these, such a path names a
// host or a device.
func hiddenNetworkPath(rest string) string {
	for i := range rest {
		if !strings.HasPrefix(rest[i:], "//") || path.Clean("/"+rest[:i]) != "/" {
			continue
		}
		switch tail := strings.TrimLeft(rest[i:], "/") + "/"; {
		case hasPrefixFold(tail, "?/UNC/"), hasPrefixFold(tail, "./UNC/"):
			return networkPath
		case strings.HasPrefix(tail, "?/"), strings.HasPrefix(tail, "./"):
			return devicePath
		}
		return networkPath
	}
	return ""
}

func isLetter(c byte) bool { return c|0x20 >= 'a' && c|0x20 <= 'z' }
