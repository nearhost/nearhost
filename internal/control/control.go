// Package control is the local API of the background core: a small versioned
// HTTP API on a Unix socket in the run directory, through which the CLI asks
// the core what it is doing and tells it to stop or to look at the hosts file
// again.
//
// It is not the agent API (internal/agentapi). That one is offered to coding
// agents, and forwarded to servers; this one is for the user's own commands on
// this machine, so it has its own socket, is never forwarded, and is reachable
// only by the user who owns the run directory.
package control

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"time"

	"github.com/nearhost/nearhost/internal/config"
	"github.com/nearhost/nearhost/internal/report"
)

// APIVersion is the version of the API, the /v1 in its paths. Info reports it,
// so a client can tell a core it cannot talk to from one that is not running.
const APIVersion = 1

// SocketName is the name of the control socket in the run directory.
const SocketName = "control.sock"

// SocketPath is where the control socket of the core with the run directory
// runDir listens.
func SocketPath(runDir string) string {
	return filepath.Join(runDir, SocketName)
}

// StartedBy says how the core came to be running, so a command can say what
// stopping it will undo.
type StartedBy string

const (
	// StartedService is a core started by the login service.
	StartedService StartedBy = "service"
	// StartedDetached is a core started in the background by nearhost -d.
	StartedDetached StartedBy = "detached"
	// StartedTUI is a core started in the background by bare nearhost, the
	// terminal interface, because none was running.
	StartedTUI StartedBy = "tui"
	// StartedForeground is a core run in a terminal by nearhost daemon.
	StartedForeground StartedBy = "foreground"
)

// EnvCheck is what the core found about one thing it needs to reach: opening
// links, the SSH agent, Docker or ssh.
type EnvCheck struct {
	// Name is "browser", "ssh agent", "docker" or "ssh".
	Name string `json:"name"`
	// Level is "ok", "info", "warn" or "fail".
	Level  string `json:"level"`
	Detail string `json:"detail"`
	Fix    string `json:"fix,omitempty"`
	// Problem is the check as a message, with its code and fix steps; nil
	// when Level is "ok".
	Problem *report.Message `json:"problem,omitempty"`
}

// StopBody says more of a stop. An older core ignores it.
type StopBody struct {
	// ForGood is whether the user stopped the core, rather than something that
	// starts it again.
	ForGood bool `json:"forGood,omitempty"`
}

// Info describes a running core.
type Info struct {
	API       int       `json:"api"`
	Version   string    `json:"version"`
	PID       int       `json:"pid"`
	Started   time.Time `json:"started"`
	StartedBy StartedBy `json:"startedBy"`
	// Reloads is whether the core applies config changes as they are saved.
	Reloads bool `json:"reloads"`
}

// ServerInfo is the state of one server, as the core last saw it.
type ServerInfo struct {
	Name    string `json:"name"`
	State   string `json:"state"`
	Message string `json:"message"`
	// Problem is why the server is not connected, as a message whose
	// title is Message; nil when there is none.
	Problem *report.Message `json:"problem,omitempty"`
}

// ProjectInfo is the state of one project, as the core last saw it.
type ProjectInfo struct {
	Name    string `json:"name"`
	State   string `json:"state"`
	Message string `json:"message"`
	URL     string `json:"url"`
	// NetworkURL is the project's address on the network, or "" when the
	// core does not serve it there.
	NetworkURL string `json:"network_url,omitempty"`
	// Problem is Message as a message, with its code and fix; nil when the
	// state needs nothing.
	Problem *report.Message `json:"problem,omitempty"`
}

// Status is what GET /v1/status answers: the core and everything it serves.
type Status struct {
	Info     Info          `json:"info"`
	Servers  []ServerInfo  `json:"servers"`
	Projects []ProjectInfo `json:"projects"`
	// Approvals is what waits for an answer, oldest first, with the
	// .nearhostrc changes after the queue's requests.
	Approvals []ApprovalInfo `json:"approvals"`
	// Page is the address of Nearhost's page, without its key, or "" when
	// the page is not served.
	Page string `json:"page"`
	// Update is the newer release the core has found, without "v", or ""
	// when none is known.
	Update string `json:"update,omitempty"`
	// Network is how the core serves to other devices; nil when the config
	// does not turn networked mode on.
	Network *NetworkInfo `json:"network,omitempty"`
	// Push is how pushes to the paired devices go; nil when there is nothing
	// to say, and from a core older than it.
	Push *PushStatus `json:"push,omitempty"`
	// Link is the link to another core; nil when there is none, and from a
	// core older than it. One whose file can't be read is not linked, and has
	// a problem.
	Link *LinkInfo `json:"link,omitempty"`
}

// PushStatus is how pushes to the paired devices go, for status.
type PushStatus struct {
	// Problem is why the push file can't be used, or "".
	Problem string `json:"problem,omitempty"`
	// Devices are the paired devices that have subscribed at some time, in
	// the order they are listed.
	Devices []DevicePush `json:"devices"`
}

// NetworkInfo is how the core serves to the network.
type NetworkInfo struct {
	// On is whether the config turns networked mode on.
	On bool `json:"on"`
	// Listening is whether the core listens on the network, so a device
	// can reach it.
	Listening bool `json:"listening"`
	// URL is the page's address on the network, or "" when it is not served.
	URL string `json:"url"`
	// Certificates is "acme" or "ca".
	Certificates string `json:"certificates"`
	// Problem is why the core serves less than the config asks, or "".
	Problem string `json:"problem,omitempty"`
	// ProblemKind is which problem it is: "no-page", "no-token",
	// "bad-token", "no-firewall" or "apply-failed"; "" for none, or from a
	// core that does not say.
	ProblemKind string `json:"problem_kind,omitempty"`
	// HTTPPort is the port the core serves plain HTTP on, where the
	// certificate profile is; 0 from a core that does not say.
	HTTPPort int `json:"http_port,omitempty"`
}

// ApprovalInfo is one request that waits for an answer, as status lists it.
type ApprovalInfo struct {
	ID string `json:"id"`
	// Summary says what is asked, in a sentence without its full stop.
	Summary string `json:"summary"`
	// URL is the page's link to answer it, or "" when the page is not served.
	URL string `json:"url"`
}

// errorBody is the part of a failed request's body that clients before
// problem details read: the error's title.
type errorBody struct {
	Error string `json:"error"`
}

// wsaConnRefused is Windows' WSAECONNREFUSED, which a dial of a socket nobody
// listens on fails with there. syscall has no Errno for it on Windows.
const wsaConnRefused = 10061

// wsaNetDown is Windows' WSAENETDOWN. Dialling a unix socket whose folder is
// missing fails with it there, where Linux and macOS say ENOENT.
const wsaNetDown = 10050

// nobodyListens reports whether err from dialling the socket means that
// nothing answers on it: the file is missing, or is left over from a core that
// has gone.
func nobodyListens(err error) bool {
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ECONNREFUSED) {
		return true
	}
	var errno syscall.Errno
	return runtime.GOOS == "windows" && errors.As(err, &errno) && (errno == wsaConnRefused || errno == wsaNetDown)
}

// SSHHost is a host named in the SSH config of the core's machine, as
// `ssh -G` resolves it.
type SSHHost struct {
	// Alias is the name the SSH config gives it.
	Alias string `json:"alias"`
	Host  string `json:"host"`
	User  string `json:"user"`
	Port  int    `json:"port"`
}

// SSHHostList is what GET /v1/setup/ssh-hosts answers.
type SSHHostList struct {
	Hosts []SSHHost `json:"hosts"`
}

// ServerSetup is a server as its edit form shows it.
type ServerSetup struct {
	Name    string `json:"name"`
	SSHHost string `json:"sshHost"`
	// Host, User and Port are what `ssh -G` resolves SSHHost to.
	Host string `json:"host"`
	User string `json:"user"`
	Port int    `json:"port"`
	// Projects are the names of the projects on the server.
	Projects []string `json:"projects"`
}

// HostKey is the host key an SSH host shows.
type HostKey struct {
	Host string `json:"host"`
	Port int    `json:"port"`
	// Fingerprint is the key's SHA256 fingerprint as ssh shows it, or ""
	// when the host is not reached directly.
	Fingerprint string `json:"fingerprint"`
	KeyType     string `json:"keyType"`
	// Known is "yes", "no" or "changed": whether known_hosts holds this
	// key for the host, none, or another. It is "no" when Direct is false,
	// with Fingerprint and KeyType "".
	Known string `json:"known"`
	// Direct is whether the host is reached without ProxyJump or
	// ProxyCommand. Only such a host's key can be fetched.
	Direct bool `json:"direct"`
}

// CheckResult is what a check or a key install that logged in answers.
type CheckResult struct {
	OK bool `json:"ok"`
}

// SSHKey is an SSH key on the core's machine.
type SSHKey struct {
	// Path is the private key's file, or where it would be made.
	Path        string `json:"path"`
	PublicKey   string `json:"publicKey"`
	Fingerprint string `json:"fingerprint"`
	Exists      bool   `json:"exists"`
}

// Folders are the folders in a folder.
type Folders struct {
	Path string `json:"path"`
	// Parent is the folder Path is in, or "" at the top of what may be
	// listed.
	Parent string `json:"parent"`
	// Folders are the names of the folders in Path, sorted.
	Folders []string `json:"folders"`
	// Truncated is whether there were more than are listed.
	Truncated bool `json:"truncated"`
}

// Draft is what the core worked out about a folder, to start the project
// form with.
type Draft struct {
	Name   string       `json:"name"`
	Alias  string       `json:"alias"`
	Path   string       `json:"path"`
	Routes []SetupRoute `json:"routes"`
	// Preset is the preset that worked out the routes; nil for none.
	Preset           *PresetMatch      `json:"preset,omitempty"`
	SuggestedPresets []SuggestedPreset `json:"suggestedPresets"`
	Nearhostrc       NearhostrcState   `json:"nearhostrc"`
	// NeedsApproval is what the folder's .nearhostrc asks for that needs
	// the user's approval.
	NeedsApproval []ApprovalItem `json:"needsApproval"`
	Advice        []Advisory     `json:"advice"`
	// Notes are notes about working the draft out, such as a trusted
	// registry that cannot be read; never nil.
	Notes []string `json:"notes"`
	// RegistryQuestion is whether to ask about trusting the official
	// preset registry.
	RegistryQuestion bool `json:"registryQuestion"`
}

// PresetMatch is the preset that worked out a draft's routes.
type PresetMatch struct {
	// Name is <registry>/<name>, or <name> for a local preset.
	Name string `json:"name"`
	// From is the registry's repository, owner/name, or "local".
	From string `json:"from"`
}

// SuggestedPreset is a preset a trusted registry offers for a folder.
type SuggestedPreset struct {
	// Name is <registry>/<name>.
	Name string `json:"name"`
	// Registry is the registry's repository, owner/name.
	Registry    string `json:"registry"`
	Description string `json:"description"`
}

// NearhostrcState is whether a folder has a .nearhostrc, and why it cannot
// be used when it cannot.
type NearhostrcState struct {
	Found bool `json:"found"`
	// Problem says why the file cannot be used, such as one with the code
	// nearhostrc.invalid; nil when it can, or there is none.
	Problem *report.Message `json:"problem,omitempty"`
}

// The kinds of ApprovalItem.
const (
	ApprovalHost          = "host"
	ApprovalLoopback      = "loopback"
	ApprovalDockerClients = "docker_clients"
)

// ApprovalItem is one thing a .nearhostrc asks for that needs the user's
// approval.
type ApprovalItem struct {
	// Key names the item, the same from one read of the file to the next.
	Key string `json:"key"`
	// Kind is ApprovalHost, ApprovalLoopback or ApprovalDockerClients.
	Kind string `json:"kind"`
	Host string `json:"host,omitempty"`
	Port int    `json:"port,omitempty"`
	// Text says what is asked and why it needs approval, in a sentence.
	Text string `json:"text"`
	// PublicAddress is, for a host, the public address DNS gives it, which
	// serving it here hides on the core's machine.
	PublicAddress string `json:"publicAddress,omitempty"`
}

// Advisory is advice about a project's setup, shown and never applied.
type Advisory struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Snippet string `json:"snippet,omitempty"`
}

// SetupRoute is one port of a project, as the project form edits it.
type SetupRoute struct {
	Port  int         `json:"port"`
	Role  config.Role `json:"role"`
	Label string      `json:"label,omitempty"`
	Hosts []string    `json:"hosts"`
}

// NamesResult says what is wrong with a project's name and alias; each is
// nil when it is fine.
type NamesResult struct {
	Name  *report.Message `json:"name,omitempty"`
	Alias *report.Message `json:"alias,omitempty"`
}

// ProjectSetup is a project as its edit form shows it.
type ProjectSetup struct {
	Name    string       `json:"name"`
	Server  string       `json:"server"`
	Path    string       `json:"path"`
	Alias   string       `json:"alias"`
	Enabled bool         `json:"enabled"`
	Routes  []SetupRoute `json:"routes"`
	// Warnings, on the answer to a save, say what went wrong besides,
	// though the project was saved: setup.proposal-ended when the agent's
	// proposal it was to accept was no longer waiting.
	Warnings []*report.Message `json:"warnings,omitempty"`
}

// RegistryResult is what answering the registry question did.
type RegistryResult struct {
	// Note says why the registry could not be trusted; "" when it was, or
	// was not to be.
	Note string `json:"note,omitempty"`
}

// PresetsResult is what enabling presets did.
type PresetsResult struct {
	// Notes has one for each preset that could not be enabled.
	Notes []string `json:"notes"`
}

// ServerBody is a server to save.
type ServerBody struct {
	Name    string `json:"name"`
	SSHHost string `json:"sshHost"`
}

// SSHHostBody names the SSH host to reach.
type SSHHostBody struct {
	SSHHost string `json:"sshHost"`
}

// TrustBody is the SSH host whose key to trust, and the fingerprint of the
// key the user saw.
type TrustBody struct {
	SSHHost     string `json:"sshHost"`
	Fingerprint string `json:"fingerprint"`
}

// InstallKeyBody is the SSH host to install the key on, the fingerprint of
// its trusted key, and the account's password.
type InstallKeyBody struct {
	SSHHost     string `json:"sshHost"`
	Fingerprint string `json:"fingerprint"`
	Password    Secret `json:"password"`
}

// DetectBody is the folder to work out a project from.
type DetectBody struct {
	Server string `json:"server"`
	Path   string `json:"path"`
	// Project is the project being edited, or "".
	Project string `json:"project,omitempty"`
}

// NamesBody is the name and alias to check.
type NamesBody struct {
	Name  string `json:"name"`
	Alias string `json:"alias"`
	// Project is the project being edited, or "".
	Project string `json:"project,omitempty"`
}

// The answers to the registry question.
const (
	RegistryTrust  = "trust"
	RegistryNotNow = "not-now"
	RegistryNever  = "never"
)

// RegistryBody is the answer to whether to trust the official preset
// registry: RegistryTrust, RegistryNotNow or RegistryNever.
type RegistryBody struct {
	Answer string `json:"answer"`
}

// PresetsBody is the presets to enable, each <registry>/<name>.
type PresetsBody struct {
	Names []string `json:"names"`
}

// ProjectBody is a project to save. The core reads its .nearhostrc again and
// records what was approved: the client never sends it.
type ProjectBody struct {
	Name    string       `json:"name"`
	Server  string       `json:"server"`
	Path    string       `json:"path"`
	Alias   string       `json:"alias"`
	Enabled bool         `json:"enabled"`
	Routes  []SetupRoute `json:"routes"`
	// Approve is the key of each ApprovalItem the user approved.
	Approve []string `json:"approve"`
	// Proposal is the id of an agent's proposal the save accepts under the
	// saved name, or "".
	Proposal string `json:"proposal,omitempty"`
}
