package setup

import (
	"context"
	"fmt"
	"strings"

	"github.com/nearhost/nearhost/internal/config"
	"github.com/nearhost/nearhost/internal/control"
	"github.com/nearhost/nearhost/internal/nearhostrc"
	"github.com/nearhost/nearhost/internal/report"
	"github.com/nearhost/nearhost/internal/safetext"
)

// The pieces of a draft the API answers for a folder. Discovery itself runs
// in internal/cli, in the one function the interface's add form also calls,
// so the two cannot drift; these turn what it found into the API's types.

// ApprovalKey names it, the same from one read of a .nearhostrc to the next,
// so a save can say which items were approved: host/<port>/<host> with the
// host in lower case, loopback/<port>, or the option's name.
func ApprovalKey(it nearhostrc.Item) string {
	switch {
	case it.Host != "":
		return fmt.Sprintf("%s/%d/%s", control.ApprovalHost, it.Port, strings.ToLower(it.Host))
	case it.Option == nearhostrc.OptionLoopback:
		return fmt.Sprintf("%s/%d", control.ApprovalLoopback, it.Port)
	}
	return it.Option
}

// approvalKind is the API's kind of it.
func approvalKind(it nearhostrc.Item) string {
	switch {
	case it.Host != "":
		return control.ApprovalHost
	case it.Option == nearhostrc.OptionLoopback:
		return control.ApprovalLoopback
	}
	return it.Option
}

// PublicLookup is the first address DNS gives host that is not loopback; ok
// is false when there is none, or it could not be checked.
type PublicLookup func(ctx context.Context, host string) (addr string, ok bool)

// Approvals is items as the API lists them, in their order, each host with
// the public address lookup gives it. The lookups end when ctx does; a host
// not looked up by then has no address. lookup may be nil. It is never nil,
// so it encodes as [] when there are none.
func Approvals(ctx context.Context, items []nearhostrc.Item, lookup PublicLookup) []control.ApprovalItem {
	out := []control.ApprovalItem{}
	for _, it := range items {
		a := control.ApprovalItem{Key: ApprovalKey(it), Kind: approvalKind(it), Port: it.Port}
		if it.Host == "" {
			a.Text = fmt.Sprintf("%s (%s)", safetext.Line(it.Name()), it.Why)
		} else {
			a.Host = it.Host
			a.Text = fmt.Sprintf("%s on port %d (%s)", safetext.Line(it.Host), it.Port, it.Why)
			if lookup != nil && ctx.Err() == nil {
				if addr, ok := lookup(ctx, it.Host); ok && ctx.Err() == nil {
					a.PublicAddress = addr
				}
			}
		}
		out = append(out, a)
	}
	return out
}

// NearhostrcState is whether a folder has a .nearhostrc, from what reading
// and merging it gave: found, and the error that keeps it from being used.
// A file that could not be read is there, so it is found too. The problem
// keeps the error's code, or is nearhostrc.invalid.
func NearhostrcState(found bool, err error) control.NearhostrcState {
	if err == nil {
		return control.NearhostrcState{Found: found}
	}
	m, ok := report.As(err)
	if !ok {
		m = report.Errorf(report.NearhostrcInvalid, "%s", err).Wrap(err)
	}
	return control.NearhostrcState{Found: true, Problem: m}
}

// RegistryQuestion reports whether to ask about trusting the official
// preset registry: when none is trusted and the user has not said never.
func RegistryQuestion(cfg *config.Config) bool {
	return len(cfg.Registries) == 0 && !cfg.RegistryPromptOff()
}

// SetupRoutes is routes as the project form edits them. Hosts are never
// nil, so they encode as [].
func SetupRoutes(routes []config.Route) []control.SetupRoute {
	out := make([]control.SetupRoute, 0, len(routes))
	for _, r := range routes {
		hosts := append([]string{}, r.Hosts...)
		out = append(out, control.SetupRoute{Port: r.Port, Role: r.Role, Label: r.Label, Hosts: hosts})
	}
	return out
}
