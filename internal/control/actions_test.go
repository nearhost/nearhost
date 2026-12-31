package control

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nearhost/nearhost/internal/config"
	"github.com/nearhost/nearhost/internal/proxy"
	"github.com/nearhost/nearhost/internal/report"
	"github.com/nearhost/nearhost/internal/testutil"
)

// errEnded is the marker the fake's ended errors wrap.
var errEnded = fmt.Errorf("the agent gave up: %w", ErrRequestEnded)

// actionFake is a Backend whose actions record what they are asked and return
// err, when they can fail.
type actionFake struct {
	*fakeBackend
	amu  sync.Mutex
	log  []string
	err  error
	slow time.Duration // how long AnswerPassthrough takes
}

func (f *actionFake) record(format string, args ...any) error {
	f.amu.Lock()
	defer f.amu.Unlock()
	f.log = append(f.log, fmt.Sprintf(format, args...))
	return f.err
}

func (f *actionFake) recorded() []string {
	f.amu.Lock()
	defer f.amu.Unlock()
	return append([]string(nil), f.log...)
}

func (f *actionFake) StartProject(_ context.Context, n string) error {
	return f.record("StartProject %q", n)
}
func (f *actionFake) StopProject(_ context.Context, n string) error {
	return f.record("StopProject %q", n)
}
func (f *actionFake) Recheck(_ context.Context, n string) error { return f.record("Recheck %q", n) }
func (f *actionFake) AcceptChange(n, sha string) error {
	return f.record("AcceptChange %q %q", n, sha)
}
func (f *actionFake) DeclineChange(n, sha string) { f.record("DeclineChange %q %q", n, sha) }
func (f *actionFake) ConnectServer(_ context.Context, n string) error {
	return f.record("ConnectServer %q", n)
}
func (f *actionFake) DisconnectServer(_ context.Context, n string) error {
	return f.record("DisconnectServer %q", n)
}
func (f *actionFake) ReconnectServer(_ context.Context, n string) error {
	return f.record("ReconnectServer %q", n)
}
func (f *actionFake) Reload(context.Context) error { return f.record("Reload") }
func (f *actionFake) AcceptProposal(id, n string)  { f.record("AcceptProposal %q %q", id, n) }
func (f *actionFake) DeclineProposal(id, r string) { f.record("DeclineProposal %q %q", id, r) }
func (f *actionFake) AnswerPassthrough(_ context.Context, id, a string) error {
	time.Sleep(f.slow)
	return f.record("AnswerPassthrough %q %q", id, a)
}
func (f *actionFake) ClosePassthrough(_ context.Context, id string) error {
	return f.record("ClosePassthrough %q", id)
}
func (f *actionFake) AnswerDocument(_ context.Context, id, a string) error {
	return f.record("AnswerDocument %q %q", id, a)
}
func (f *actionFake) OpenDocument(id string) error    { return f.record("OpenDocument %q", id) }
func (f *actionFake) RemoveDocuments(id string) error { return f.record("RemoveDocuments %q", id) }
func (f *actionFake) AnswerMedia(_ context.Context, id, a string) (string, error) {
	if a == "no" {
		return "", f.record("AnswerMedia %q %q", id, a)
	}
	return "c1", f.record("AnswerMedia %q %q", id, a)
}
func (f *actionFake) OpenMedia(id string) error   { return f.record("OpenMedia %q", id) }
func (f *actionFake) RemoveMedia(id string) error { return f.record("RemoveMedia %q", id) }
func (f *actionFake) RevokeGrant(s, r, k string) error {
	return f.record("RevokeGrant %q %q %q", s, r, k)
}
func (f *actionFake) Captured(id string) (proxy.Exchange, bool) {
	f.record("Captured %q", id)
	if id == "gone" {
		return proxy.Exchange{}, false
	}
	return proxy.Exchange{ID: id, Method: "POST", Host: "shop.test", Status: 201, ReqBody: []byte("hi")}, true
}
func (f *actionFake) Replay(_ context.Context, id string) (int, error) {
	return 202, f.record("Replay %q", id)
}
func (f *actionFake) PageKeyURL() (string, error) {
	return "https://nearhost.localhost/?k=abc", f.record("PageKeyURL")
}

// fakePassword is the password the fake's InstallKey takes. Its record says
// whether the password came through whole, never the password.
const fakePassword = "hunter2 \"quoted\" \u00e9\n"

// fakeRoutes are the routes the fake's drafts and projects have.
var fakeRoutes = []SetupRoute{
	{Port: 3000, Role: config.RoleWeb, Label: "app", Hosts: []string{"api.shop.test"}},
	{Port: 5432, Role: config.RoleLoopback, Hosts: nil},
}

func (f *actionFake) SSHHosts(context.Context) ([]SSHHost, error) {
	return []SSHHost{{Alias: "build", Host: "build.lan", User: "dev", Port: 2222}}, f.record("SSHHosts")
}
func (f *actionFake) ServerSetup(name string) (ServerSetup, error) {
	return ServerSetup{Name: name, SSHHost: "dev@build.lan:2222", Host: "build.lan", User: "dev", Port: 2222, Projects: []string{"shop"}},
		f.record("ServerSetup %q", name)
}
func (f *actionFake) HostKey(_ context.Context, h string) (HostKey, error) {
	return HostKey{Host: "build.lan", Port: 22, Fingerprint: "SHA256:abc", KeyType: "ssh-ed25519", Known: "no", Direct: true},
		f.record("HostKey %q", h)
}
func (f *actionFake) TrustHostKey(_ context.Context, h, fp string) error {
	return f.record("TrustHostKey %q %q", h, fp)
}
func (f *actionFake) CheckServer(_ context.Context, h string) error {
	return f.record("CheckServer %q", h)
}
func (f *actionFake) SSHKey(_ context.Context, h string) (SSHKey, error) {
	return SSHKey{Path: "/home/dev/.ssh/id_ed25519", PublicKey: "ssh-ed25519 AAAA dev@leto", Fingerprint: "SHA256:key", Exists: true},
		f.record("SSHKey %q", h)
}
func (f *actionFake) CreateSSHKey(context.Context) (SSHKey, error) {
	return SSHKey{Path: "/home/dev/.ssh/id_ed25519", PublicKey: "ssh-ed25519 AAAA dev@leto", Fingerprint: "SHA256:new", Exists: true},
		f.record("CreateSSHKey")
}
func (f *actionFake) InstallKey(_ context.Context, h, fp string, password []byte) error {
	return f.record("InstallKey %q %q whole=%v", h, fp, string(password) == fakePassword)
}
func (f *actionFake) AddServer(s ServerBody) (ServerSetup, error) {
	return ServerSetup{Name: s.Name, SSHHost: s.SSHHost, Host: "build.lan", Port: 22}, f.record("AddServer %q %q", s.Name, s.SSHHost)
}
func (f *actionFake) EditServer(name string, s ServerBody) (ServerSetup, error) {
	return ServerSetup{Name: s.Name, SSHHost: s.SSHHost, Host: "build.lan", Port: 22}, f.record("EditServer %q %q %q", name, s.Name, s.SSHHost)
}
func (f *actionFake) RemoveServer(name string) error { return f.record("RemoveServer %q", name) }
func (f *actionFake) Folders(_ context.Context, server, path string) (Folders, error) {
	return Folders{Path: "/home/dev/code", Parent: "/home/dev", Folders: []string{"api", "shop"}, Truncated: true},
		f.record("Folders %q %q", server, path)
}
func (f *actionFake) Detect(_ context.Context, d DetectBody) (Draft, error) {
	return Draft{
		Name: "shop", Alias: "shop.test", Path: d.Path, Routes: fakeRoutes,
		Preset:           &PresetMatch{Name: "official/laravel", From: "nearhost/presets"},
		SuggestedPresets: []SuggestedPreset{{Name: "official/vite", Registry: "nearhost/presets", Description: "Vite"}},
		Nearhostrc:       NearhostrcState{Found: true, Problem: report.Errorf(report.NearhostrcInvalid, "The .nearhostrc is not valid YAML.")},
		NeedsApproval: []ApprovalItem{
			{Key: "host:shop.com", Kind: ApprovalHost, Host: "shop.com", Port: 3000, Text: "Serve shop.com, a real domain.", PublicAddress: "203.0.113.7"},
			{Key: "docker_clients", Kind: ApprovalDockerClients, Text: "Serve the project to containers."},
		},
		Advice:           []Advisory{{Code: "advice.vite-host", Message: "Let Vite answer the alias.", Snippet: "server.allowedHosts"}},
		RegistryQuestion: true,
	}, f.record("Detect %q %q %q", d.Server, d.Path, d.Project)
}
func (f *actionFake) CheckNames(n NamesBody) (NamesResult, error) {
	return NamesResult{Name: report.Errorf(report.SetupNameTaken, "A project is already called %s.", n.Name)},
		f.record("CheckNames %q %q %q", n.Name, n.Alias, n.Project)
}
func (f *actionFake) AnswerRegistry(_ context.Context, a string) (string, error) {
	return "The registry could not be reached.", f.record("AnswerRegistry %q", a)
}
func (f *actionFake) EnablePresets(_ context.Context, names []string) ([]string, error) {
	return []string{"official/vite could not be fetched."}, f.record("EnablePresets %q", names)
}
func (f *actionFake) ProjectSetup(name string) (ProjectSetup, error) {
	return ProjectSetup{Name: name, Server: "build", Path: "/home/dev/shop", Alias: "shop.test", Enabled: true, Routes: fakeRoutes},
		f.record("ProjectSetup %q", name)
}
func (f *actionFake) AddProject(_ context.Context, p ProjectBody) (ProjectSetup, error) {
	return ProjectSetup{Name: p.Name, Server: p.Server, Path: p.Path, Alias: p.Alias, Enabled: p.Enabled, Routes: p.Routes},
		f.record("AddProject %q %q %q %q %v %d %q %q", p.Name, p.Server, p.Path, p.Alias, p.Enabled, len(p.Routes), p.Approve, p.Proposal)
}
func (f *actionFake) EditProject(_ context.Context, name string, p ProjectBody) (ProjectSetup, error) {
	return ProjectSetup{Name: p.Name, Server: p.Server, Path: p.Path, Alias: p.Alias, Enabled: p.Enabled, Routes: p.Routes},
		f.record("EditProject %q %q %d %q", name, p.Name, len(p.Routes), p.Approve)
}
func (f *actionFake) RemoveProject(name string) error { return f.record("RemoveProject %q", name) }

func newActionFake() *actionFake { return &actionFake{fakeBackend: newFake()} }

func TestActionsReachTheBackend(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		want string
		// canFail is whether the backend method returns an error.
		canFail bool
		call    func(c *Client) error
	}{
		{"StartProject", `StartProject "shop"`, true, func(c *Client) error { return c.StartProject(ctx, "shop") }},
		{"StopProject", `StopProject "shop"`, true, func(c *Client) error { return c.StopProject(ctx, "shop") }},
		{"Recheck", `Recheck "shop"`, true, func(c *Client) error { return c.Recheck(ctx, "shop") }},
		{"AcceptChange", `AcceptChange "shop" "abc123"`, true, func(c *Client) error { return c.AcceptChange(ctx, "shop", "abc123") }},
		{"DeclineChange", `DeclineChange "shop" "abc123"`, false, func(c *Client) error { return c.DeclineChange(ctx, "shop", "abc123") }},
		{"ConnectServer", `ConnectServer "leto"`, true, func(c *Client) error { return c.ConnectServer(ctx, "leto") }},
		{"DisconnectServer", `DisconnectServer "leto"`, true, func(c *Client) error { return c.DisconnectServer(ctx, "leto") }},
		{"ReconnectServer", `ReconnectServer "leto"`, true, func(c *Client) error { return c.ReconnectServer(ctx, "leto") }},
		{"Reload", `Reload`, true, func(c *Client) error { return c.Reload(ctx) }},
		{"AcceptProposal", `AcceptProposal "p1" "shop"`, false, func(c *Client) error { return c.AcceptProposal(ctx, "p1", "shop") }},
		{"DeclineProposal", `DeclineProposal "p1" "not mine"`, false, func(c *Client) error { return c.DeclineProposal(ctx, "p1", "not mine") }},
		{"AnswerPassthrough", `AnswerPassthrough "r1" "always"`, true, func(c *Client) error { return c.AnswerPassthrough(ctx, "r1", "always") }},
		{"ClosePassthrough", `ClosePassthrough "t1"`, true, func(c *Client) error { return c.ClosePassthrough(ctx, "t1") }},
		{"AnswerDocument", `AnswerDocument "r2" "yes"`, true, func(c *Client) error { return c.AnswerDocument(ctx, "r2", "yes") }},
		{"OpenDocument", `OpenDocument "d1"`, true, func(c *Client) error { return c.OpenDocument(ctx, "d1") }},
		{"RemoveDocuments", `RemoveDocuments "d1"`, true, func(c *Client) error { return c.RemoveDocuments(ctx, "d1") }},
		{"AnswerMedia", `AnswerMedia "r3" "yes"`, true, func(c *Client) error {
			id, err := c.AnswerMedia(ctx, "r3", "yes")
			if err == nil && id != "c1" {
				return fmt.Errorf("AnswerMedia = %q, want c1", id)
			}
			return err
		}},
		{"AnswerMedia no", `AnswerMedia "r3" "no"`, true, func(c *Client) error {
			id, err := c.AnswerMedia(ctx, "r3", "no")
			if err == nil && id != "" {
				return fmt.Errorf("AnswerMedia = %q, want none", id)
			}
			return err
		}},
		{"OpenMedia", `OpenMedia "c1"`, true, func(c *Client) error { return c.OpenMedia(ctx, "c1") }},
		{"RemoveMedia", `RemoveMedia "c1"`, true, func(c *Client) error { return c.RemoveMedia(ctx, "c1") }},
		{"RevokeGrant", `RevokeGrant "leto" "claude" "document"`, true, func(c *Client) error { return c.RevokeGrant(ctx, "leto", "claude", "document") }},
		{"Replay", `Replay "x1"`, true, func(c *Client) error {
			status, err := c.Replay(ctx, "x1")
			if err == nil && status != 202 {
				return fmt.Errorf("Replay status = %d, want 202", status)
			}
			return err
		}},
		{"PageKeyURL", `PageKeyURL`, true, func(c *Client) error {
			u, err := c.PageKeyURL(ctx)
			if err == nil && u != "https://nearhost.localhost/?k=abc" {
				return fmt.Errorf("PageKeyURL = %q", u)
			}
			return err
		}},
		{"SSHHosts", `SSHHosts`, true, func(c *Client) error {
			hosts, err := c.SSHHosts(ctx)
			if err == nil && (len(hosts) != 1 || hosts[0].Alias != "build" || hosts[0].Port != 2222) {
				return fmt.Errorf("SSHHosts = %+v", hosts)
			}
			return err
		}},
		{"ServerSetup", `ServerSetup "a b"`, true, func(c *Client) error {
			s, err := c.ServerSetup(ctx, "a b")
			if err == nil && (s.Name != "a b" || len(s.Projects) != 1) {
				return fmt.Errorf("ServerSetup = %+v", s)
			}
			return err
		}},
		{"HostKey", `HostKey "build"`, true, func(c *Client) error {
			k, err := c.HostKey(ctx, "build")
			if err == nil && (k.Fingerprint != "SHA256:abc" || k.Known != "no" || !k.Direct) {
				return fmt.Errorf("HostKey = %+v", k)
			}
			return err
		}},
		{"TrustHostKey", `TrustHostKey "build" "SHA256:abc"`, true, func(c *Client) error { return c.TrustHostKey(ctx, "build", "SHA256:abc") }},
		{"CheckServer", `CheckServer "build"`, true, func(c *Client) error { return c.CheckServer(ctx, "build") }},
		{"SSHKey", `SSHKey "dev@build.lan:2222"`, true, func(c *Client) error {
			k, err := c.SSHKey(ctx, "dev@build.lan:2222")
			if err == nil && (!k.Exists || k.Fingerprint != "SHA256:key") {
				return fmt.Errorf("SSHKey = %+v", k)
			}
			return err
		}},
		{"CreateSSHKey", `CreateSSHKey`, true, func(c *Client) error {
			k, err := c.CreateSSHKey(ctx)
			if err == nil && k.Fingerprint != "SHA256:new" {
				return fmt.Errorf("CreateSSHKey = %+v", k)
			}
			return err
		}},
		{"InstallKey", `InstallKey "build" "SHA256:abc" whole=true`, true, func(c *Client) error {
			return c.InstallKey(ctx, "build", "SHA256:abc", []byte(fakePassword))
		}},
		{"AddServer", `AddServer "build" "dev@build.lan"`, true, func(c *Client) error {
			s, err := c.AddServer(ctx, ServerBody{Name: "build", SSHHost: "dev@build.lan"})
			if err == nil && s.Name != "build" {
				return fmt.Errorf("AddServer = %+v", s)
			}
			return err
		}},
		{"EditServer", `EditServer "a b" "build" "dev@build.lan"`, true, func(c *Client) error {
			s, err := c.EditServer(ctx, "a b", ServerBody{Name: "build", SSHHost: "dev@build.lan"})
			if err == nil && s.Name != "build" {
				return fmt.Errorf("EditServer = %+v", s)
			}
			return err
		}},
		{"RemoveServer", `RemoveServer "a b"`, true, func(c *Client) error { return c.RemoveServer(ctx, "a b") }},
		{"Folders", `Folders "build" "code & more"`, true, func(c *Client) error {
			f, err := c.Folders(ctx, "build", "code & more")
			if err == nil && (len(f.Folders) != 2 || !f.Truncated) {
				return fmt.Errorf("Folders = %+v", f)
			}
			return err
		}},
		{"Detect", `Detect "build" "/home/dev/shop" "shop"`, true, func(c *Client) error {
			d, err := c.Detect(ctx, DetectBody{Server: "build", Path: "/home/dev/shop", Project: "shop"})
			if err == nil && (d.Preset == nil || len(d.NeedsApproval) != 2 || d.Nearhostrc.Problem == nil || !d.RegistryQuestion) {
				return fmt.Errorf("Detect = %+v", d)
			}
			return err
		}},
		{"CheckNames", `CheckNames "shop" "shop.test" ""`, true, func(c *Client) error {
			n, err := c.CheckNames(ctx, NamesBody{Name: "shop", Alias: "shop.test"})
			if err == nil && (n.Name == nil || n.Name.Code != report.SetupNameTaken || n.Alias != nil) {
				return fmt.Errorf("CheckNames = %+v", n)
			}
			return err
		}},
		{"AnswerRegistry", `AnswerRegistry "not-now"`, true, func(c *Client) error {
			note, err := c.AnswerRegistry(ctx, "not-now")
			if err == nil && note == "" {
				return errors.New("AnswerRegistry gave no note")
			}
			return err
		}},
		{"EnablePresets", `EnablePresets ["official/vite"]`, true, func(c *Client) error {
			notes, err := c.EnablePresets(ctx, []string{"official/vite"})
			if err == nil && len(notes) != 1 {
				return fmt.Errorf("EnablePresets = %q", notes)
			}
			return err
		}},
		{"ProjectSetup", `ProjectSetup "shop"`, true, func(c *Client) error {
			p, err := c.ProjectSetup(ctx, "shop")
			if err == nil && (p.Server != "build" || len(p.Routes) != 2) {
				return fmt.Errorf("ProjectSetup = %+v", p)
			}
			return err
		}},
		{"AddProject", `AddProject "shop" "build" "/home/dev/shop" "shop.test" true 2 ["host:shop.com"] "p1"`, true, func(c *Client) error {
			p, err := c.AddProject(ctx, ProjectBody{Name: "shop", Server: "build", Path: "/home/dev/shop", Alias: "shop.test",
				Enabled: true, Routes: fakeRoutes, Approve: []string{"host:shop.com"}, Proposal: "p1"})
			if err == nil && (p.Name != "shop" || len(p.Routes) != 2) {
				return fmt.Errorf("AddProject = %+v", p)
			}
			return err
		}},
		{"EditProject", `EditProject "shop" "store" 0 []`, true, func(c *Client) error {
			p, err := c.EditProject(ctx, "shop", ProjectBody{Name: "store", Server: "build", Path: "/home/dev/shop", Alias: "store.test"})
			if err == nil && p.Name != "store" {
				return fmt.Errorf("EditProject = %+v", p)
			}
			return err
		}},
		{"RemoveProject", `RemoveProject "shop"`, true, func(c *Client) error { return c.RemoveProject(ctx, "shop") }},
		{"Captured", `Captured "x1"`, false, func(c *Client) error {
			ex, ok := c.Captured(ctx, "x1")
			if !ok || ex.ID != "x1" || ex.Status != 201 || string(ex.ReqBody) != "hi" {
				return fmt.Errorf("Captured = %+v, %v", ex, ok)
			}
			return nil
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newActionFake()
			c := dial(t, serve(t, b))
			if err := tc.call(c); err != nil {
				t.Fatalf("the call failed: %v", err)
			}
			if got := b.recorded(); len(got) != 1 || got[0] != tc.want {
				t.Fatalf("the backend got %q, want [%s]", got, tc.want)
			}
			if !tc.canFail {
				return
			}
			b.err = errors.New("the server is not connected")
			err := tc.call(c)
			if err == nil || err.Error() != b.err.Error() {
				t.Fatalf("the call's error = %v, want %q", err, b.err)
			}
		})
	}
}

func TestAnswerPassthroughEnded(t *testing.T) {
	b := newActionFake()
	b.err = errEnded
	c := dial(t, serve(t, b))
	err := c.AnswerPassthrough(context.Background(), "r1", "yes")
	if !errors.Is(err, ErrRequestEnded) {
		t.Fatalf("error = %v, want ErrRequestEnded", err)
	}
	if err.Error() != errEnded.Error() {
		t.Fatalf("error reads %q, want %q", err, errEnded)
	}
}

// An Always allow for media that was not saved still served the files, so its
// error says which collection they are.
func TestAnswerMediaAllowNotSaved(t *testing.T) {
	b := newActionFake()
	b.err = fmt.Errorf("open, but: %w", ErrAllowNotSaved)
	c := dial(t, serve(t, b))
	id, err := c.AnswerMedia(context.Background(), "r3", "always")
	if id != "c1" || !errors.Is(err, ErrAllowNotSaved) {
		t.Fatalf("AnswerMedia = %q, %v; want c1 and ErrAllowNotSaved", id, err)
	}
	if id, err = c.AnswerMedia(context.Background(), "r3", "no"); id != "" || err == nil {
		t.Fatalf("with nothing served: %q, %v", id, err)
	}
}

// An answer whose Always allow was not saved says so, with the core's words,
// and with the end of its request when that came too.
func TestAnswerAllowNotSaved(t *testing.T) {
	b := newActionFake()
	c := dial(t, serve(t, b))
	ctx := context.Background()
	b.err = fmt.Errorf("opened, but: %w", ErrAllowNotSaved)
	err := c.AnswerDocument(ctx, "r1", "always")
	if !errors.Is(err, ErrAllowNotSaved) || errors.Is(err, ErrRequestEnded) || err.Error() != b.err.Error() {
		t.Fatalf("error = %v, want ErrAllowNotSaved alone, in the core's words", err)
	}
	b.err = fmt.Errorf("%w: %w", errEnded, ErrAllowNotSaved)
	err = c.AnswerPassthrough(ctx, "r2", "always")
	if !errors.Is(err, ErrAllowNotSaved) || !errors.Is(err, ErrRequestEnded) || err.Error() != b.err.Error() {
		t.Fatalf("error = %v, want both marks, in the core's words", err)
	}
	b.err = errEnded
	if err := c.AnswerPassthrough(ctx, "r3", "yes"); errors.Is(err, ErrAllowNotSaved) {
		t.Fatalf("an ended answer = %v, marked as not saved", err)
	}
}

// CapturedExchange tells an exchange no longer kept from a core that cannot
// be asked.
func TestCapturedExchangeSaysWhy(t *testing.T) {
	c := dial(t, serve(t, newActionFake()))
	if _, err := c.CapturedExchange(context.Background(), "gone"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("not kept: %v, want ErrNotFound", err)
	}
	none := newClient(SocketPath(testutil.TempDir(t, "ctn")))
	if _, err := none.CapturedExchange(context.Background(), "gone"); err == nil || errors.Is(err, ErrNotFound) {
		t.Fatalf("no core: %v, want an error that is not ErrNotFound", err)
	}
}

func TestAnswerHasNoFiveSecondCap(t *testing.T) {
	old := callTimeout
	// Wide enough that a quick call on a loaded Windows runner still fits
	// under the cap, and the slow answer still runs well past it.
	callTimeout = 500 * time.Millisecond
	t.Cleanup(func() { callTimeout = old })
	b := newActionFake()
	b.slow = time.Second
	c := dial(t, serve(t, b))
	if err := c.AnswerPassthrough(context.Background(), "r1", "yes"); err != nil {
		t.Fatalf("a slow answer failed: %v", err)
	}
	// The routes that do not block keep the cap.
	b.slow = 0
	if err := c.Recheck(context.Background(), "shop"); err != nil {
		t.Fatal(err)
	}
}

func TestNonBlockingActionsKeepTheCap(t *testing.T) {
	old := callTimeout
	callTimeout = 50 * time.Millisecond
	t.Cleanup(func() { callTimeout = old })
	hang := &hangingBackend{actionFake: newActionFake(), release: make(chan struct{})}
	c := dial(t, serve(t, hang))
	// Registered after serve, so the hanging call returns before the
	// server's cleanup waits for its answer to be checked.
	t.Cleanup(func() { close(hang.release) })
	if err := c.ConnectServer(context.Background(), "leto"); err == nil {
		t.Fatal("a call that hangs came back without an error")
	}
}

type hangingBackend struct {
	*actionFake
	release chan struct{}
}

func (h *hangingBackend) ConnectServer(context.Context, string) error {
	<-h.release
	return nil
}

func TestCapturedGone(t *testing.T) {
	c := dial(t, serve(t, newActionFake()))
	ex, ok := c.Captured(context.Background(), "gone")
	if ok || ex.ID != "" {
		t.Fatalf("Captured = %+v, %v, want the zero Exchange and false", ex, ok)
	}
}

func TestNamesAreEscaped(t *testing.T) {
	b := newActionFake()
	c := dial(t, serve(t, b))
	if err := c.StartProject(context.Background(), "a b/c"); err != nil {
		t.Fatal(err)
	}
	if got := b.recorded(); len(got) != 1 || got[0] != `StartProject "a b/c"` {
		t.Fatalf("the backend got %q", got)
	}
	if esc("a b/c") != url.PathEscape("a b/c") {
		t.Fatal("names are not escaped as paths")
	}
}

func TestUnknownAnswerRefused(t *testing.T) {
	b := newActionFake()
	c := dial(t, serve(t, b))
	for _, path := range []string{"/v1/passthroughs/requests/r1/answer", "/v1/documents/requests/r1/answer", "/v1/media/requests/r1/answer"} {
		err := c.act(context.Background(), path, map[string]string{"answer": "maybe"}, nil, true)
		if err == nil || !strings.Contains(err.Error(), "maybe") {
			t.Fatalf("%s: error = %v, want one that names the answer", path, err)
		}
		code, _, rerr := c.send(context.Background(), http.MethodPost, path, []byte(`{"answer":"maybe"}`), true)
		if rerr != nil || code != http.StatusBadRequest {
			t.Fatalf("%s = %d, %v, want 400", path, code, rerr)
		}
	}
	if got := b.recorded(); len(got) != 0 {
		t.Fatalf("the backend was called: %q", got)
	}
}

func TestNotFoundAndMethodsAnswerInJSON(t *testing.T) {
	c := dial(t, serve(t, newActionFake()))
	for _, tc := range []struct {
		method, path string
		want         int
	}{
		{"GET", "/v1/projects/shop/start", http.StatusMethodNotAllowed},
		{"POST", "/v1/page", http.StatusMethodNotAllowed},
		{"POST", "/v1/captured/x1", http.StatusMethodNotAllowed},
		{"POST", "/v1/projects/shop/explode", http.StatusNotFound},
		{"GET", "/v1/nothing", http.StatusNotFound},
	} {
		code, body, err := c.raw(context.Background(), tc.method, tc.path)
		if err != nil {
			t.Fatal(err)
		}
		if code != tc.want || !jsonHasError(body) {
			t.Errorf("%s %s = %d %q, want %d with a JSON error", tc.method, tc.path, code, body, tc.want)
		}
	}
}

func TestUnimplementedActions(t *testing.T) {
	// fakeBackend leaves the actions to UnimplementedActions.
	c := dial(t, serve(t, newFake()))
	ctx := context.Background()
	const text = "this Nearhost cannot do that yet"
	for name, err := range map[string]error{
		"StartProject":      c.StartProject(ctx, "shop"),
		"AnswerPassthrough": c.AnswerPassthrough(ctx, "r1", "yes"),
		"Reload":            c.Reload(ctx),
		"RevokeGrant":       c.RevokeGrant(ctx, "a", "b", "c"),
		"AddProject":        second(c.AddProject(ctx, ProjectBody{Name: "shop", Server: "local", Path: "/x", Alias: "shop.test"})),
		"ProjectSetup":      second(c.ProjectSetup(ctx, "shop")),
		"RemoveServer":      c.RemoveServer(ctx, "build"),
		"InstallKey":        c.InstallKey(ctx, "build", "SHA256:abc", []byte("pw")),
	} {
		if !errors.Is(err, ErrUnimplemented) || err.Error() != text {
			t.Errorf("%s: error = %v, want ErrUnimplemented", name, err)
		}
	}
	code, body, err := c.raw(ctx, http.MethodPost, "/v1/config/reload")
	if err != nil || code != http.StatusNotImplemented || !strings.Contains(string(body), text) {
		t.Fatalf("reload = %d %q, %v, want 501", code, body, err)
	}
	for _, tc := range []struct{ method, path, body string }{
		{http.MethodPost, "/v1/servers", `{"name":"build","sshHost":"build.lan"}`},
		{http.MethodGet, "/v1/setup/ssh-hosts", ""},
		{http.MethodDelete, "/v1/projects/shop", ""},
	} {
		var data []byte
		if tc.body != "" {
			data = []byte(tc.body)
		}
		code, body, err := c.send(ctx, tc.method, tc.path, data, true)
		if err != nil || code != http.StatusNotImplemented || !strings.Contains(string(body), text) {
			t.Errorf("%s %s = %d %q, %v, want 501", tc.method, tc.path, code, body, err)
		}
	}
	if _, ok := c.Captured(ctx, "x"); ok {
		t.Error("Captured found something")
	}
	if err := c.DeclineProposal(ctx, "p", "no"); err != nil {
		t.Errorf("DeclineProposal: %v", err)
	}
}

func (f *actionFake) Environment(context.Context) ([]EnvCheck, error) {
	return []EnvCheck{
		{Name: "browser", Level: "ok", Detail: "can open links"},
		{Name: "docker", Level: "warn", Detail: "down", Fix: "start Docker"},
	}, f.record("Environment")
}

func TestEnvironmentRoute(t *testing.T) {
	f := newActionFake()
	c := dial(t, serve(t, f))
	got, err := c.Environment(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := []EnvCheck{
		{Name: "browser", Level: "ok", Detail: "can open links"},
		{Name: "docker", Level: "warn", Detail: "down", Fix: "start Docker"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Environment = %+v, want %+v", got, want)
	}
	if rec := f.recorded(); len(rec) != 1 || rec[0] != "Environment" {
		t.Errorf("backend calls = %v, want [Environment]", rec)
	}
}

func TestEnvironmentFailureIsNotNoRoute(t *testing.T) {
	f := newActionFake()
	f.err = errors.New("probe broke")
	c := dial(t, serve(t, f))
	_, err := c.Environment(context.Background())
	if err == nil || errors.Is(err, ErrNoRoute) {
		t.Errorf("error = %v, want a failure that is not ErrNoRoute", err)
	}
}

// TestEnvironmentOlderCore has Environment ask a core that has no such route,
// as an older release is: whatever the 404 says, the error is ErrNoRoute.
func TestEnvironmentOlderCore(t *testing.T) {
	for name, handler := range map[string]http.HandlerFunc{
		"plain": http.NotFound,
		"json": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			w.Write([]byte(`{"error":"no such route: /v1/environment"}` + "\n"))
		},
		"problem": func(w http.ResponseWriter, r *http.Request) {
			fail(w, http.StatusNotFound, report.Errorf(report.ControlNoRoute, "no such route: /v1/environment"))
		},
	} {
		t.Run(name, func(t *testing.T) {
			path := SocketPath(testutil.TempDir(t, "old"))
			l, err := net.Listen("unix", path)
			if err != nil {
				t.Fatal(err)
			}
			srv := &http.Server{Handler: handler}
			go srv.Serve(l)
			t.Cleanup(func() { srv.Close() })
			_, err = newClient(path).Environment(context.Background())
			if !errors.Is(err, ErrNoRoute) {
				t.Errorf("error = %v, want ErrNoRoute", err)
			}
		})
	}
}

// pairFake is a backend that pairs and lists devices.
type pairFake struct {
	*fakeBackend
	offErr   error
	devices  []DeviceInfo
	revoked  []string
	rechecks int
}

func (f *pairFake) Pair() (PairInfo, error) {
	if f.offErr != nil {
		return PairInfo{}, f.offErr
	}
	return PairInfo{Code: "ABCD2345", URL: "https://nearhost.x/pair/ABCD2345", Expires: time.Date(2026, 11, 25, 10, 0, 0, 0, time.UTC)}, nil
}
func (f *pairFake) PairStatus(code string) (PairState, error) {
	if code == "DONE2345" {
		return PairState{Device: "iPad", Paired: true}, nil
	}
	return PairState{Expired: code == "OLD23456"}, nil
}
func (f *pairFake) Devices() ([]DeviceInfo, error) { return f.devices, nil }
func (f *pairFake) RevokeDevice(name string) error {
	if name != "iPad" {
		return ErrDeviceUnknown
	}
	f.revoked = append(f.revoked, name)
	return nil
}

func (f *pairFake) RecheckFirewall() error {
	f.rechecks++
	return nil
}

// The firewall recheck route asks the backend to look for the rule.
func TestRecheckFirewallRoute(t *testing.T) {
	b := &pairFake{fakeBackend: newFake()}
	c := dial(t, serve(t, b))
	if err := c.RecheckFirewall(context.Background()); err != nil || b.rechecks != 1 {
		t.Fatalf("RecheckFirewall = %v, rechecks %d, want 1", err, b.rechecks)
	}
}

func TestPairRoutes(t *testing.T) {
	ctx := context.Background()
	b := &pairFake{fakeBackend: newFake()}
	c := dial(t, serve(t, b))
	got, err := c.Pair(ctx)
	if err != nil || got.Code != "ABCD2345" || got.URL != "https://nearhost.x/pair/ABCD2345" || got.Expires.IsZero() {
		t.Fatalf("Pair = %+v, %v", got, err)
	}
	code, _, rerr := c.send(ctx, http.MethodPost, "/v1/pair", nil, true)
	if rerr != nil || code != http.StatusCreated {
		t.Fatalf("POST /v1/pair = %d, %v, want 201", code, rerr)
	}
	st, err := c.PairStatus(ctx, "DONE2345")
	if err != nil || st.Device != "iPad" || !st.Paired || st.Expired {
		t.Fatalf("PairStatus = %+v, %v", st, err)
	}
	st, err = c.PairStatus(ctx, "OLD23456")
	if err != nil || st.Paired || !st.Expired {
		t.Fatalf("PairStatus expired = %+v, %v", st, err)
	}
	b.offErr = ErrNetworkOff
	_, err = c.Pair(ctx)
	if m, ok := report.As(err); !ok || m.Code != report.NetworkOff {
		t.Fatalf("Pair on a core with no network = %v, want code %s", err, report.NetworkOff)
	}
	code, _, _ = c.send(ctx, http.MethodPost, "/v1/pair", nil, true)
	if code != http.StatusConflict {
		t.Fatalf("POST /v1/pair with network off = %d, want 409", code)
	}
}

func TestDevicesRoutes(t *testing.T) {
	ctx := context.Background()
	seen := time.Date(2026, 11, 25, 9, 0, 0, 0, time.UTC)
	b := &pairFake{fakeBackend: newFake(), devices: []DeviceInfo{{Name: "iPad", Paired: seen, LastSeen: seen, LastAddr: "192.168.77.9"}}}
	c := dial(t, serve(t, b))
	got, err := c.Devices(ctx)
	if err != nil || len(got) != 1 || got[0].Name != "iPad" || got[0].LastAddr != "192.168.77.9" || !got[0].LastSeen.Equal(seen) {
		t.Fatalf("Devices = %+v, %v", got, err)
	}
	if err := c.RevokeDevice(ctx, "iPad"); err != nil || len(b.revoked) != 1 {
		t.Fatalf("RevokeDevice = %v, revoked %v", err, b.revoked)
	}
	err = c.RevokeDevice(ctx, "Nope")
	if m, ok := report.As(err); !ok || m.Code != report.DeviceUnknown {
		t.Fatalf("RevokeDevice unknown = %v, want code %s", err, report.DeviceUnknown)
	}
	code, _, _ := c.send(ctx, http.MethodDelete, "/v1/devices/Nope", nil, true)
	if code != http.StatusNotFound {
		t.Fatalf("DELETE unknown = %d, want 404", code)
	}
	b.devices = nil
	if got, err := c.Devices(ctx); err != nil || got == nil || len(got) != 0 {
		t.Fatalf("no devices = %+v, %v, want an empty list", got, err)
	}
}

// Writes to a project the core does not have answer 404 with the catalog's
// code for it, as the schema says.
func TestWritesToAnUnknownProjectAre404(t *testing.T) {
	b := newActionFake()
	b.err = report.Errorf(report.CoreUnknownProject, "There is no project called %q.", "nosuch")
	c := dial(t, serve(t, b))
	for _, route := range []string{"start", "stop", "recheck"} {
		code, body, err := c.send(context.Background(), http.MethodPost, "/v1/projects/nosuch/"+route, nil, true)
		if err != nil || code != http.StatusNotFound || !strings.Contains(string(body), "core.unknown-project") {
			t.Errorf("%s = %d %s, %v, want 404 core.unknown-project", route, code, body, err)
		}
	}
}

// second returns the error of a call that returns a value and an error.
func second[T any](_ T, err error) error { return err }

// The setup routes' problems answer with their code's status and carry
// their facts in data, as the schema types them.
func TestSetupProblemsCarryTheirData(t *testing.T) {
	ctx := context.Background()
	b := newActionFake()
	c := dial(t, serve(t, b))

	b.err = report.Errorf(report.SSHPasswordRefused, "build refused the password.").With("attemptsLeft", 2)
	code, body, err := c.send(ctx, http.MethodPost, "/v1/setup/ssh/install-key", []byte(`{"sshHost":"build","fingerprint":"SHA256:abc","password":"pw"}`), true)
	if err != nil || code != http.StatusUnauthorized {
		t.Fatalf("install-key refused = %d %s, %v, want 401", code, body, err)
	}
	err = c.InstallKey(ctx, "build", "SHA256:abc", []byte("pw"))
	if m, ok := report.As(err); !ok || m.Code != report.SSHPasswordRefused || m.Data["attemptsLeft"] != float64(2) {
		t.Fatalf("InstallKey = %v, want ssh.password-refused with attemptsLeft 2", err)
	}

	items := []ApprovalItem{{Key: "host:shop.com", Kind: ApprovalHost, Host: "shop.com", Port: 3000, Text: "Serve shop.com, a real domain."}}
	b.err = report.Errorf(report.SetupNeedsApproval, "The .nearhostrc asks for what was not approved.").With("approvals", items)
	_, err = c.AddProject(ctx, ProjectBody{Name: "shop", Server: "local", Path: "/x", Alias: "shop.test"})
	if m, ok := report.As(err); !ok || m.Code != report.SetupNeedsApproval || m.Data["approvals"] == nil {
		t.Fatalf("AddProject = %v, want setup.needs-approval with approvals", err)
	}
	code, _, _ = c.send(ctx, http.MethodPost, "/v1/projects", []byte(`{"name":"shop","server":"local","path":"/x","alias":"shop.test","enabled":true,"routes":[],"approve":[]}`), true)
	if code != http.StatusConflict {
		t.Fatalf("POST /v1/projects needing approval = %d, want 409", code)
	}
}

// The setup reads refuse an empty or missing server or SSH host, and reach
// nothing.
func TestSetupQueriesNeedTheirHost(t *testing.T) {
	b := newActionFake()
	c := dial(t, serve(t, b))
	for _, path := range []string{"/v1/setup/folders", "/v1/setup/folders?server=", "/v1/setup/folders?server=&path=code", "/v1/setup/key", "/v1/setup/key?sshHost="} {
		code, body, err := c.raw(context.Background(), http.MethodGet, path)
		if err != nil || code != http.StatusBadRequest || !strings.Contains(string(body), "control.bad-request") {
			t.Errorf("GET %s = %d %s, %v, want 400 control.bad-request", path, code, body, err)
		}
	}
	if got := b.recorded(); len(got) != 0 {
		t.Fatalf("the backend was called: %q", got)
	}
}

// A problem the core says may be tried again later answers with
// Retry-After, in whole seconds rounded up, so the app can say when.
func TestProblemsCarryRetryAfter(t *testing.T) {
	b := newActionFake()
	c := dial(t, serve(t, b))
	b.err = RetryAfter(report.Errorf(report.SSHPasswordAttempts, "Too many passwords were refused."), 90*time.Second+300*time.Millisecond)
	req, err := http.NewRequest(http.MethodPost, "http://nearhost/v1/setup/ssh/install-key", strings.NewReader(`{"sshHost":"build","fingerprint":"SHA256:abc","password":"pw"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests || resp.Header.Get("Retry-After") != "91" {
		t.Errorf("install-key locked = %d, Retry-After %q; want 429, 91", resp.StatusCode, resp.Header.Get("Retry-After"))
	}
	if d, ok := RetryAfterOf(b.err); !ok || d != 90*time.Second+300*time.Millisecond {
		t.Errorf("RetryAfterOf = %v, %v", d, ok)
	}
	if _, ok := RetryAfterOf(report.Errorf(report.SSHPasswordRefused, "no")); ok {
		t.Error("RetryAfterOf a plain problem is set")
	}
}
