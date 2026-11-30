package cli

import (
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/nearhost/nearhost/internal/config"
	"github.com/nearhost/nearhost/internal/control"
	"github.com/nearhost/nearhost/internal/engine"
	"github.com/nearhost/nearhost/internal/report"
	"github.com/nearhost/nearhost/internal/setup"
	"github.com/nearhost/nearhost/internal/transport"
)

// resolveTimeout bounds one `ssh -G`, which connects to nothing.
const resolveTimeout = 10 * time.Second

// SSHHosts lists the hosts in the SSH config of this machine that are not
// yet servers, each as `ssh -G` resolves it. A host ssh cannot resolve is
// left out: nothing could connect to it.
func (o *coreOps) SSHHosts(ctx context.Context) ([]control.SSHHost, error) {
	list := o.sshHosts
	if list == nil {
		list = transport.DefaultHosts
	}
	aliases, err := list()
	if err != nil {
		return nil, err
	}
	cfg, err := config.Load(o.path)
	if err != nil {
		return nil, err
	}
	configured := map[string]bool{}
	for _, s := range cfg.Servers {
		configured[s.SSHHost] = true
	}
	hosts := []control.SSHHost{}
	for _, alias := range aliases {
		if configured[alias] || setup.HostProblem(alias) != nil {
			continue
		}
		h, err := o.resolve(ctx, alias)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			continue
		}
		h.Alias = alias
		hosts = append(hosts, h)
	}
	return hosts, nil
}

// resolve is what `ssh -G` says sshHost means.
func (o *coreOps) resolve(ctx context.Context, sshHost string) (control.SSHHost, error) {
	ctx, cancel := context.WithTimeout(ctx, resolveTimeout)
	defer cancel()
	out, err := o.ssh.config(ctx, sshHost)
	if err != nil {
		return control.SSHHost{}, err
	}
	h := control.SSHHost{
		Host: transport.ConfigValue(out, "hostname"),
		User: transport.ConfigValue(out, "user"),
		Port: 22,
	}
	if h.Host == "" {
		h.Host = sshHost
	}
	if n, err := strconv.Atoi(transport.ConfigValue(out, "port")); err == nil && n > 0 {
		h.Port = n
	}
	return h, nil
}

// ServerSetup is the server called name as its edit form shows it. The
// local server has none.
func (o *coreOps) ServerSetup(name string) (control.ServerSetup, error) {
	cfg, err := config.Load(o.path)
	if err != nil {
		return control.ServerSetup{}, err
	}
	return o.serverSetup(cfg, name)
}

func (o *coreOps) serverSetup(cfg *config.Config, name string) (control.ServerSetup, error) {
	srv, ok := cfg.Server(name)
	if !ok || name == config.LocalServer {
		return control.ServerSetup{}, report.Errorf(report.ControlNotFound, "there is no server called %q", name)
	}
	out := control.ServerSetup{Name: srv.Name, SSHHost: srv.SSHHost, Projects: []string{}}
	for _, p := range cfg.Projects {
		if p.Server == name {
			out.Projects = append(out.Projects, p.Name)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), resolveTimeout)
	defer cancel()
	if h, err := o.resolve(ctx, srv.SSHHost); err == nil {
		out.Host, out.User, out.Port = h.Host, h.User, h.Port
	} else {
		// ssh -G could not say: show what the host says of itself.
		out.User, out.Host, out.Port = setup.SplitSSHHost(srv.SSHHost)
		if out.Port == 0 {
			out.Port = 22
		}
	}
	return out, nil
}

// CheckServer logs in to sshHost as connecting a server would, and names
// why ssh refused when it did.
func (o *coreOps) CheckServer(ctx context.Context, sshHost string) error {
	if err := setup.HostProblem(sshHost); err != nil {
		return err
	}
	files, err := o.ssh.openServer(ctx, config.Server{Name: sshHost, SSHHost: sshHost}, checkAgain)
	if err != nil {
		if _, ok := report.As(err); ok || errors.Is(err, context.Canceled) {
			return err
		}
		return report.Errorf(report.SSHUnreachable, "ssh %s failed.", sshHost).Quote(err.Error()).Wrap(err)
	}
	return files.close()
}

// AddServer saves a new server, and applies it.
func (o *coreOps) AddServer(s control.ServerBody) (control.ServerSetup, error) {
	srv := config.Server{Name: s.Name, SSHHost: s.SSHHost}
	if err := o.saveConfig(func(cfg *config.Config) error { return setup.AddServer(cfg, srv) }); err != nil {
		return control.ServerSetup{}, err
	}
	return o.ServerSetup(srv.Name)
}

// EditServer saves the server called name as s, which may rename it and
// carries a rename to its projects, and applies it.
func (o *coreOps) EditServer(name string, s control.ServerBody) (control.ServerSetup, error) {
	srv := config.Server{Name: s.Name, SSHHost: s.SSHHost}
	if err := o.saveConfig(func(cfg *config.Config) error { return setup.RenameServer(cfg, name, srv) }); err != nil {
		return control.ServerSetup{}, err
	}
	return o.ServerSetup(srv.Name)
}

// RemoveServer removes the server called name and its projects, and applies
// that.
func (o *coreOps) RemoveServer(name string) error {
	return o.saveConfig(func(cfg *config.Config) error { return setup.RemoveServer(cfg, name) })
}

// saveConfig edits the config file as edit does, then applies what it saved
// at once, so the interface and the engine see it without waiting for the
// poll. A save that applies badly is said as the watcher says it, and is
// still saved.
func (o *coreOps) saveConfig(fn func(cfg *config.Config) error) error {
	if err := o.edit(fn); err != nil {
		return err
	}
	if o.eng == nil {
		return nil
	}
	if err := o.Reload(context.Background()); err != nil {
		w := badConfig(o.path, err)
		o.eng.Events().Publish(engine.Event{Message: w.Title, Report: w})
	}
	return nil
}
