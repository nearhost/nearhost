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

// SplitSSHHost splits an SSH host written as [user@]host[:port], with an
// IPv6 host in brackets, into its parts. A part that is absent is "" or 0.
func SplitSSHHost(sshHost string) (user, host string, port int) {
	host = sshHost
	if u, rest, ok := strings.Cut(host, "@"); ok {
		user, host = u, rest
	}
	if strings.HasPrefix(host, "[") {
		if end := strings.Index(host, "]"); end > 0 {
			inner, rest := host[1:end], host[end+1:]
			if rest == "" {
				return user, inner, 0
			}
			if p, err := strconv.Atoi(strings.TrimPrefix(rest, ":")); err == nil && strings.HasPrefix(rest, ":") {
				return user, inner, p
			}
		}
		return user, host, 0
	}
	// A bare name has at most one colon; more is an IPv6 address.
	if h, p, ok := strings.Cut(host, ":"); ok && !strings.Contains(p, ":") {
		if n, err := strconv.Atoi(p); err == nil {
			return user, h, n
		}
	}
	return user, host, 0
}

// JoinSSHHost is the inverse of SplitSSHHost.
func JoinSSHHost(user, host string, port int) string {
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	if port != 0 {
		host = net.JoinHostPort(strings.Trim(host, "[]"), strconv.Itoa(port))
	}
	if user != "" {
		host = user + "@" + host
	}
	return host
}
