package cli

import (
	"cmp"
	"context"
	"encoding/pem"
	"errors"
	"strings"
	"sync/atomic"
	"time"

	"github.com/nearhost/nearhost/internal/config"
	"github.com/nearhost/nearhost/internal/control"
	"github.com/nearhost/nearhost/internal/engine"
	"github.com/nearhost/nearhost/internal/link"
	"github.com/nearhost/nearhost/internal/notify"
	"github.com/nearhost/nearhost/internal/proxy"
	"github.com/nearhost/nearhost/internal/report"
)

// openLink makes the core's link to another core, over link.json in the data
// directory. core is this core's ID, and eng holds the run's engine once there
// is one.
func openLink(core string, eng *atomic.Pointer[engine.Engine], push *notify.PushStore) (*link.Service, error) {
	path, err := config.LinkPath()
	if err != nil {
		return nil, err
	}
	return link.New(link.Options{
		File: link.OpenFile(path), Core: core, Push: push, Now: time.Now,
		Self: func() (link.Self, error) { return linkSelf(core, eng.Load()) },
	}), nil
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
	linked, machine, expired := o.notes.link.CodeState(code)
	return control.LinkCodeState{Linked: linked, Machine: machine, Expired: expired}, nil
}

// JoinLink links this core with the one that gave url.
func (o *coreOps) JoinLink(ctx context.Context, url string) (control.LinkInfo, error) {
	if _, err := o.notes.link.Join(ctx, url); err != nil {
		return control.LinkInfo{}, err
	}
	return o.LinkInfo()
}

// LinkInfo is the link there is, without its secrets.
func (o *coreOps) LinkInfo() (control.LinkInfo, error) {
	p, seen, linked, err := o.notes.link.Other()
	if err != nil || !linked {
		return control.LinkInfo{}, err
	}
	return control.LinkInfo{Linked: true, Machine: p.Machine, URL: p.URL, Joined: p.Joined, LastSeen: seen}, nil
}

// Unlink ends the link, and says whether the other core ended it too.
func (o *coreOps) Unlink() (told bool, err error) { return o.notes.link.Unlink() }
