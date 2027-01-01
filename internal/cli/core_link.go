package cli

import (
	"cmp"
	"context"
	"encoding/pem"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nearhost/nearhost/internal/config"
	"github.com/nearhost/nearhost/internal/control"
	"github.com/nearhost/nearhost/internal/engine"
	"github.com/nearhost/nearhost/internal/hostname"
	"github.com/nearhost/nearhost/internal/link"
	"github.com/nearhost/nearhost/internal/notify"
	"github.com/nearhost/nearhost/internal/proxy"
	"github.com/nearhost/nearhost/internal/report"
	"github.com/nearhost/nearhost/internal/setup"
)

// openLink makes the core's link to another core, over link.json in the data
// directory, for what notes holds. core is this core's ID, and eng holds the
// run's engine once there is one. The clients that follow hub are told to ask
// again when a link is made or ended.
func openLink(core string, eng *atomic.Pointer[engine.Engine], notes *notifications, hub *control.Hub) (*link.Service, error) {
	path, err := config.LinkPath()
	if err != nil {
		return nil, err
	}
	return link.New(link.Options{
		File: link.OpenFile(path), Core: core, Now: time.Now,
		Push: notes.push, Notes: notes.Service, Store: notes.history, Tokens: notes.tokens, Paired: notes.paired,
		Self: func() (link.Self, error) { return linkSelf(core, eng.Load()) },
		Log:  linkLog(eng),
		// Released apps know this kind. The terminal's client asks every second
		// anyway, and takes no notice of it.
		Changed: func() { hub.Publish(control.Envelope{Kind: control.KindConfig}) },
		Joined: func(machine, id string) {
			name := "" // a core is joined only once it runs
			if e := eng.Load(); e != nil {
				name = e.MachineName()
			}
			notes.SendOwn(joinedNotification(cmp.Or(name, "this machine"), machine, id))
		},
	}), nil
}

// joinedNotification tells the user of this core, on the machine own, that the
// one on machine used a code from it, which someone else may have had. Of the two
// only this core tells, as they share a list.
func joinedNotification(own, machine, id string) notify.Notification {
	return notify.Notification{
		ID: id, Event: notify.EventDevices, Title: cmp.Or(machine, "Another Nearhost") + " was linked", Link: "/machine",
		Source: notify.Source{Name: own},
	}
}

// linkMachines lists the machines this core knows, for the other core to tell
// the senders of notifications by: this one, as its own notifications name it,
// and then the servers, each with what hostKeys gives for its SSH host. An
// error says that some lack their keys, and they are listed without.
func (o *coreOps) linkMachines(ctx context.Context) ([]link.Machine, error) {
	return linkMachines(ctx, o.eng.MachineName(), o.eng.Config().Servers, func(ctx context.Context, sshHost string) ([]string, error) {
		cfg, err := o.hostConfig(ctx, sshHost)
		if err != nil {
			return nil, err
		}
		return setup.KnownKeys(cfg)
	})
}

func linkMachines(ctx context.Context, own string, servers []config.Server, hostKeys func(ctx context.Context, sshHost string) ([]string, error)) ([]link.Machine, error) {
	list := make([]link.Machine, 1+len(servers))
	list[0] = link.Machine{Name: cmp.Or(own, "this machine"), Keys: setup.OwnHostKeys()}
	errs := make([]error, len(servers))
	var asked sync.WaitGroup
	for i, srv := range servers {
		asked.Go(func() {
			list[i+1].Name = srv.Name
			list[i+1].Keys, errs[i] = hostKeys(ctx, srv.SSHHost)
			list[i+1].KeysUnknown = errs[i] != nil
		})
	}
	asked.Wait()
	return list, errors.Join(errs...)
}

// linkLog returns what takes the link's messages to where the core's others
// go: its log, and the clients that watch it.
func linkLog(eng *atomic.Pointer[engine.Engine]) func(*report.Message) {
	return func(m *report.Message) {
		if e := eng.Load(); e != nil {
			e.Events().Publish(engine.Event{Message: m.Title, Report: m})
			return
		}
		report.To(context.Background(), m) // starting
	}
}

// linkSelf is this core as the other one is told of it, or why it can't be
// linked: as for pairing, a core that doesn't listen on the network can't be
// reached.
func linkSelf(core string, eng *engine.Engine) (link.Self, error) {
	ns := engine.NetworkState{On: true} // starting
	if eng != nil {
		ns = eng.NetworkState()
	}
	err := pairRefusal(ns)
	if errors.Is(err, control.ErrNetworkOff) {
		return link.Self{}, report.Errorf(report.NetworkOff, "Networked mode is off, so this Nearhost can't be linked with another.").
			Because("Turn it on with a network: section in the config, which names the domain the other machine reaches this one at. See %s", networkDocs).Wrap(err)
	}
	if err != nil {
		return link.Self{}, err
	}
	if core == "" {
		return link.Self{}, report.Errorf(report.Unexpected, "This Nearhost has no ID of its own, which a link needs.").
			Because("The file it is kept in can't be read or made.").SuggestDoctor()
	}
	self := link.Self{Machine: cmp.Or(eng.MachineName(), strings.TrimPrefix(ns.URL, "https://")), URL: ns.URL}
	if ns.Certificates == "ca" {
		root, err := proxy.RootCert(eng.StorageRoot())
		if err != nil {
			return link.Self{}, report.Errorf(report.CAUnreadable, "Nearhost could not read its root certificate, which the other machine has to trust.").
				Because("%s", err).SuggestDoctor().Wrap(err)
		}
		self.RootPEM = string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: root.Raw}))
	}
	return self, nil
}

// NewLinkCode gives a link that has another core join this one.
func (o *coreOps) NewLinkCode() (control.LinkCode, error) {
	url, expires, err := o.notes.link.NewCode()
	return control.LinkCode{URL: url, Expires: expires}, err
}

// LinkCodeState says what became of the code in such a link.
func (o *coreOps) LinkCodeState(code string) (control.LinkCodeState, error) {
	return control.LinkCodeState(o.notes.link.CodeState(code)), nil
}

// JoinLink links this core with the one that gave url.
func (o *coreOps) JoinLink(ctx context.Context, url string) (control.LinkInfo, error) {
	if _, err := o.notes.link.Join(ctx, url); err != nil {
		return control.LinkInfo{}, err
	}
	return o.LinkInfo()
}

// LinkInfo is the link there is, without its secrets. A link file that can't
// be used is its problem, not an error.
func (o *coreOps) LinkInfo() (control.LinkInfo, error) {
	p, seen, linked, err := o.notes.link.Other()
	if linkFileBad(err) {
		return control.LinkInfo{Problem: linkFileProblem(o.ownMachine())}, nil
	}
	if err != nil || !linked {
		return control.LinkInfo{}, err
	}
	h := o.notes.link.How(p)
	info := control.LinkInfo{
		Linked: true, Machine: p.Machine, URL: p.URL, Joined: p.Joined, LastSeen: seen, Watch: !p.Unwatched,
		State: string(h.State), Reason: string(h.Reason), Since: h.Since, LastAnswered: h.Answered, LastCalled: h.Called,
		InStep: h.InStep, BehindSince: h.Behind, BehindReason: string(h.Lag), ClockAhead: int(h.Ahead / time.Second), KeysDiffer: o.notes.link.KeysDiffer(p),
	}
	info.Problem = linkProblem(info, o.ownMachine())
	return info, nil
}

// ownMachine is what this core's machine is called on other devices, as in the
// alerts about the link.
func (o *coreOps) ownMachine() string {
	if name := o.notes.link.OwnName(); name != "" {
		return name
	}
	host, _ := osHostname()
	return cmp.Or(hostname.Short(host), "the other machine")
}

// linkStatus is LinkInfo for status; nil when there is no link, and its file can be
// read.
func (o *coreOps) linkStatus() *control.LinkInfo {
	if o.notes == nil {
		return nil
	}
	info, err := o.LinkInfo()
	if err != nil || !info.Linked && info.Problem == "" {
		return nil
	}
	return &info
}

// removeToken ends the token called name. For one that the other core made,
// the error names the machine to remove it on.
func removeToken(tokens *notify.Tokens, name string) error {
	err := tokens.Remove(name)
	m, ok := report.As(err)
	if !ok || m.Code != report.LinkOtherToken {
		return err
	}
	path, pathErr := config.LinkPath()
	if pathErr != nil {
		return err
	}
	p, linked, fileErr := link.OpenFile(path).Peer()
	if fileErr != nil || !linked {
		return err
	}
	named := report.Errorf(report.LinkOtherToken, "That token was made on %s, and only %s can remove it.", p.Machine, p.Machine).Wrap(err)
	named.Fix = m.Fix
	return named
}

// linkFileBad reports whether err is that the link file can't be used.
func linkFileBad(err error) bool {
	m, ok := report.As(err)
	return ok && m.Code == report.LinkFile
}

// SetLinkWatch sets whether the user is told when the other core can't be
// reached.
func (o *coreOps) SetLinkWatch(on bool) (control.LinkInfo, error) {
	if err := o.notes.link.SetWatch(on); err != nil {
		return control.LinkInfo{}, err
	}
	return o.LinkInfo()
}

// Unlink ends the link, and says whether the other core ended it too.
func (o *coreOps) Unlink() (told bool, err error) { return o.notes.link.Unlink() }
