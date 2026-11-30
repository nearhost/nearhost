// Package setup holds the logic that adding, editing and removing servers
// and projects share between the interface and the core's control API, so
// that both do the same thing. It imports config and report only.
package setup

import (
	"net"
	"strconv"
	"strings"
	"unicode"

	"github.com/nearhost/nearhost/internal/config"
	"github.com/nearhost/nearhost/internal/report"
)

// HostProblem says why ssh cannot be given host, or returns nil: an SSH host
// that ssh would take for an option, or that is not one word.
func HostProblem(host string) error {
	if host == "" || strings.HasPrefix(host, "-") || strings.IndexFunc(host, unicode.IsSpace) >= 0 {
		return report.Errorf(report.SetupInvalid, "an SSH host cannot start with - or contain spaces")
	}
	return nil
}

// NameProblem says why cfg cannot take a server called name, or returns nil.
func NameProblem(cfg *config.Config, name string) error {
	switch {
	case name == "":
		return report.Errorf(report.SetupInvalid, "a server needs a name")
	case name == config.LocalServer:
		return report.Errorf(report.SetupNameTaken, "the name %q is kept for this machine", config.LocalServer)
	}
	if _, ok := cfg.Server(name); ok {
		return report.Errorf(report.SetupNameTaken, "a server called %q already exists", name)
	}
	return nil
}

// invalid is the problem of cfg refusing a change, with cfg's own words.
func invalid(err error) error {
	return report.Errorf(report.SetupInvalid, "%s", err).Wrap(err)
}

// noLongerConfigured is the problem of a server or project that has gone
// from the config.
func noLongerConfigured(name string) error {
	return report.Errorf(report.ControlNotFound, "%s is no longer in the config", name)
}

// AddServer adds s to cfg, or says why it cannot be added.
func AddServer(cfg *config.Config, s config.Server) error {
	if err := NameProblem(cfg, s.Name); err != nil {
		return err
	}
	if err := HostProblem(s.SSHHost); err != nil {
		return err
	}
	cfg.Servers = append(cfg.Servers, s)
	if err := cfg.Validate(); err != nil {
		return invalid(err)
	}
	return nil
}

// RenameServer gives the server called was s's name and host, and carries a
// new name to its projects. The local server cannot be edited.
func RenameServer(cfg *config.Config, was string, s config.Server) error {
	if was == config.LocalServer {
		return report.Errorf(report.SetupLocalServer, "the local server cannot be edited")
	}
	for i := range cfg.Servers {
		if cfg.Servers[i].Name != was {
			continue
		}
		if s.Name != was {
			if err := NameProblem(cfg, s.Name); err != nil {
				return err
			}
		}
		if err := HostProblem(s.SSHHost); err != nil {
			return err
		}
		cfg.Servers[i] = s
		for j := range cfg.Projects {
			if cfg.Projects[j].Server == was {
				cfg.Projects[j].Server = s.Name
			}
		}
		if err := cfg.Validate(); err != nil {
			return invalid(err)
		}
		return nil
	}
	return noLongerConfigured(was)
}

// RemoveServer removes the server called name from cfg, and its projects.
// The local server cannot be removed.
func RemoveServer(cfg *config.Config, name string) error {
	if name == config.LocalServer {
		return report.Errorf(report.SetupLocalServer, "the local server cannot be removed")
	}
	found := false
	var servers []config.Server
	for _, s := range cfg.Servers {
		if s.Name == name {
			found = true
			continue
		}
		servers = append(servers, s)
	}
	if !found {
		return noLongerConfigured(name)
	}
	var projects []config.Project
	for _, p := range cfg.Projects {
		if p.Server != name {
			projects = append(projects, p)
		}
	}
	cfg.Servers, cfg.Projects = servers, projects
	return nil
}

// SplitSSHHost splits an SSH host, as ssh takes its destination, into its
// parts: host, user@host, or the URI ssh://[user@]host[:port] with an IPv6
// host in brackets. A part that is absent is "" or 0. A port is only ever
// read from the URI form: user@host:port is a plain host string to ssh.
func SplitSSHHost(sshHost string) (user, host string, port int) {
	rest, uri := strings.CutPrefix(sshHost, "ssh://")
	if u, h, ok := strings.Cut(rest, "@"); ok {
		user, rest = u, h
	}
	if !uri {
		return user, rest, 0
	}
	rest = strings.TrimSuffix(rest, "/")
	if strings.HasPrefix(rest, "[") {
		if end := strings.Index(rest, "]"); end > 0 {
			inner, after := rest[1:end], rest[end+1:]
			if after == "" {
				return user, inner, 0
			}
			if p, err := strconv.Atoi(strings.TrimPrefix(after, ":")); err == nil && strings.HasPrefix(after, ":") {
				return user, inner, p
			}
		}
		return user, rest, 0
	}
	if h, p, ok := strings.Cut(rest, ":"); ok && !strings.Contains(p, ":") {
		if n, err := strconv.Atoi(p); err == nil {
			return user, h, n
		}
	}
	return user, rest, 0
}

// JoinSSHHost is the inverse of SplitSSHHost: host or user@host for port 0
// or 22, else the URI ssh://[user@]host:port, which is how ssh takes a port.
func JoinSSHHost(user, host string, port int) string {
	if user != "" {
		user += "@"
	}
	if port == 0 || port == 22 {
		return user + host
	}
	return "ssh://" + user + net.JoinHostPort(host, strconv.Itoa(port))
}
