package transport

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/pkg/sftp"

	"github.com/nearhost/nearhost/internal/remotepath"
	"github.com/nearhost/nearhost/internal/report"
)

// AgentDir is the directory in the server account's home that holds the
// sockets agents reach nearhost on.
const AgentDir = ".nearhost"

// RuntimeRoot holds each user's runtime directory, /run/user/<uid>, on a
// server with systemd. Where the server account has a private one, the
// socket goes in it and ~/.nearhost holds a link to it: SELinux on Fedora
// and its relatives keeps sshd from making sockets in home folders, but not
// there.
const RuntimeRoot = "/run/user"

// loopbackListen is the remote half of the forward to a Windows server:
// a port of the server's loopback address that the server picks.
const loopbackListen = "127.0.0.1:0"

// AgentForward is the socket a session forwards to its server, so that a
// coding agent there reaches nearhost on this machine. A server that runs
// Windows, whose sshd forwards no Unix socket, is forwarded a port of its
// loopback address instead, whose address is left in ~/.nearhost beside
// the socket's place.
type AgentForward struct {
	// Name is the socket's file name in ~/.nearhost on the server: the
	// install id and ".sock". On a Windows server the same name with
	// ".addr" holds the address of the port, and with ".token" the token.
	Name string
	// Local is what it reaches on this machine: a Unix socket, or on
	// Windows, where ssh cannot forward to one, a loopback address.
	Local string
	// Token is what a request must carry to be served at a loopback Local,
	// and "" for a socket. It is left on the server beside the socket, in
	// a file only the account can read, for the skill's script to send.
	Token string
	// Own is this machine's own agent socket. A server whose socket would
	// be at that path, and that sees the same files there, shares this
	// machine's home: it is not forwarded to, and its agents reach Nearhost
	// on Own as this machine's. Another machine can have a home at the same
	// path, as two Macs with one user name do; it is forwarded to.
	Own string
	// Loopback listens on a loopback port of this machine for a server
	// that turns out to run Windows, and returns its address and the token
	// a request there must carry: the server's port is forwarded to it.
	// It is called on each connect to such a server, so it returns the
	// same listener each time, but with a fresh token that replaces the
	// last: once the forward drops, another account on the server can
	// bind its port and catch the token sent there. nil forwards the socket whatever the server
	// runs, and the server is not asked what it runs.
	Loopback func() (local, token string, err error)
}

// AgentProblem is why agents on a server cannot reach Nearhost.
type AgentProblem int

const (
	// AgentOK: none, or not tried yet.
	AgentOK AgentProblem = iota
	// AgentNotReady: ~/.nearhost could not be readied over SFTP.
	AgentNotReady
	// AgentRefused: sshd refused the forward, as AllowStreamLocalForwarding
	// no does.
	AgentRefused
	// AgentTooLong: sshd refused the forward, and the socket's path is
	// longer than a Unix socket path can be on most systems.
	AgentTooLong
)

// tokenHeader is the header a request to a loopback agent listener carries
// its token in, as agentapi checks it.
const tokenHeader = "X-Nearhost-Token"

// maxRemoteSocket is the longest socket path every common system binds:
// sun_path holds 104 bytes on macOS and the BSDs and 108 on Linux, the
// final NUL included.
const maxRemoteSocket = 103

// AgentError is why agents on a server cannot reach Nearhost, with the
// kind of problem it is.
type AgentError struct {
	Problem AgentProblem
	Msg     string
	// Loopback is whether the forward that failed was a Windows server's,
	// from a loopback port, which sshd's AllowTcpForwarding governs, not
	// the socket's.
	Loopback bool
}

func (e *AgentError) Error() string { return e.Msg }

// Report is the message for the problem: its code, agents.not-ready,
// agents.refused or agents.path-too-long, with Msg as the title and the
// step that fixes it.
func (e *AgentError) Report() *report.Message {
	switch e.Problem {
	case AgentNotReady:
		return report.Errorf(report.AgentsNotReady, "%s", e.Msg).
			Then("Check that the server account can write ~/.nearhost, then reconnect the server.")
	case AgentTooLong:
		return report.Errorf(report.AgentsPathTooLong, "%s", e.Msg).
			Then("The server account's home directory is too long for the socket, so agents there cannot reach Nearhost.")
	}
	if e.Loopback {
		return report.Errorf(report.AgentsRefused, "%s", e.Msg).
			Then(`Set AllowTcpForwarding yes in the server's sshd_config (C:\ProgramData\ssh\sshd_config on Windows), then reconnect the server.`)
	}
	return report.Errorf(report.AgentsRefused, "%s", e.Msg).
		Then("Set AllowStreamLocalForwarding yes in the server's sshd_config, then reconnect the server.")
}

// Unwrap is the report message, so report.As finds it.
func (e *AgentError) Unwrap() error { return e.Report() }

// ErrThisMachine is returned by PrepareAgentDir when the server's socket
// would be this machine's own.
var ErrThisMachine = errors.New("the server shares this machine's home")

// SetAgentForward makes the session forward f to the server each time it
// connects. Call it before Start.
func (s *Session) SetAgentForward(f AgentForward) {
	s.mu.Lock()
	s.agent = &f
	s.mu.Unlock()
}

// applyAgent prepares ~/.nearhost on the server and forwards the agent
// socket there, on the master that has just connected. A failure leaves the
// master and its forwards as they are: it only means agents cannot reach
// nearhost from this server, which Health says.
func (s *Session) applyAgent(ctx context.Context) {
	s.mu.Lock()
	f := s.agent
	s.mu.Unlock()
	if f == nil {
		return
	}
	if f.Loopback != nil && s.serverWindows(ctx) {
		if ctx.Err() == nil {
			s.applyLoopback(ctx, *f)
		}
		return
	}
	remote, err := s.prepareAgent(ctx, *f)
	if errors.Is(err, ErrThisMachine) {
		s.mu.Lock()
		s.agentPath, s.agentErr, s.agentProblem, s.agentAddr, s.agentLocal = "", "", AgentOK, "", ""
		s.mu.Unlock()
		s.Logf("%s: agents here reach nearhost on this machine's own socket", s.Name)
		return
	}
	problem := AgentNotReady
	if err == nil {
		problem = AgentRefused
		_, err = s.controlAgent(ctx, "forward", remote, f.Local)
		if err != nil && len(remote) > maxRemoteSocket {
			// The mux client says only that the forward failed. A path this
			// long is the likely reason, and one no sshd setting fixes.
			problem = AgentTooLong
			err = errSocketTooLong(remote)
		}
	}
	if ctx.Err() != nil {
		return // stopping: what this pass found says nothing
	}
	s.mu.Lock()
	if err != nil {
		s.agentPath, s.agentErr, s.agentProblem = "", err.Error(), problem
	} else {
		s.agentPath, s.agentErr, s.agentProblem = remote, "", AgentOK
	}
	s.agentAddr, s.agentLocal, s.agentLoopback = "", "", false
	s.mu.Unlock()
	if err != nil {
		s.Logf("%s: agents unavailable: %v", s.Name, err)
		return
	}
	s.Logf("%s: agents reach nearhost at %s", s.Name, remote)
}

// applyLoopback forwards a loopback port of a Windows server, which the
// server picks, to f's loopback listener here, and leaves the port's
// address in ~/.nearhost there. A failure, as in applyAgent, leaves the
// master as it is.
func (s *Session) applyLoopback(ctx context.Context, f AgentForward) {
	fail := func(err error, problem AgentProblem) {
		if ctx.Err() != nil {
			return // stopping: what this pass found says nothing
		}
		s.mu.Lock()
		s.agentPath, s.agentErr, s.agentProblem, s.agentAddr, s.agentLocal = "", err.Error(), problem, "", ""
		s.agentLoopback = true
		s.mu.Unlock()
		s.Logf("%s: agents unavailable: %v", s.Name, err)
	}
	local, token, err := f.Loopback()
	if err != nil {
		fail(fmt.Errorf("listen for agents on a loopback port: %w", err), AgentNotReady)
		return
	}
	addrPath, err := prepareAddrWith(ctx, s.OpenSFTP, s.Name, f)
	if errors.Is(err, ErrThisMachine) {
		s.mu.Lock()
		s.agentPath, s.agentErr, s.agentProblem, s.agentAddr, s.agentLocal = "", "", AgentOK, "", ""
		s.agentLoopback = false
		s.mu.Unlock()
		s.Logf("%s: agents here reach nearhost on this machine's own socket", s.Name)
		return
	}
	if err != nil {
		fail(err, AgentNotReady)
		return
	}
	out, err := s.controlAgent(ctx, "forward", loopbackListen, local)
	if err != nil {
		fail(err, AgentRefused)
		return
	}
	port, err := strconv.Atoi(strings.TrimSpace(out))
	if err != nil || port <= 0 || port > 65535 {
		fail(fmt.Errorf("the server forwarded a loopback port but did not say which: %q", strings.TrimSpace(out)), AgentRefused)
		return
	}
	addr := "127.0.0.1:" + strconv.Itoa(port)
	if err := writeAddrWith(ctx, s.OpenSFTP, addrPath, addr, token); err != nil {
		s.controlAgent(ctx, "cancel", loopbackListen, local)
		fail(err, AgentNotReady)
		return
	}
	// Recorded even when a stop came meanwhile: the .addr is written, and
	// cancelAgent removes only what is recorded.
	s.mu.Lock()
	s.agentPath, s.agentErr, s.agentProblem, s.agentAddr, s.agentLocal = addrPath, "", AgentOK, addr, local
	s.mu.Unlock()
	if ctx.Err() != nil {
		return
	}
	s.Logf("%s: agents reach nearhost at %s, written in %s", s.Name, addr, addrPath)
}

// probeWindows says whether the server runs Windows. The software it
// announces says so first: that needs no shell, which on Windows may take
// longer to start than any probe waits. Only a server whose software says
// nothing is asked, over the master, for `uname -s`: a Windows shell, which
// has no uname, refuses it. Any other result, a failure, a timeout or an
// answer, says nothing: agents are set up as usual.
func (s *Session) probeWindows(ctx context.Context) bool {
	if sw, err := s.Software(ctx); err == nil {
		if windows, known := WindowsSoftware(sw); known {
			return windows
		}
	}
	if ctx.Err() != nil {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	// It never prompts, nor takes the master's place: with the master gone
	// it fails, as OpenSFTP does, instead of connecting on its own.
	cmd := s.control(ctx, "-o", "BatchMode=yes", "-o", "ControlMaster=no", "--", s.host, "uname", "-s")
	out, err := cmd.CombinedOutput()
	return err != nil && strings.Contains(string(out), "is not recognized")
}

// cancelAgent asks the master to stop forwarding the agent socket, before
// it exits. Whatever it answers, the master is ended next.
func (s *Session) cancelAgent(ctx context.Context) {
	s.mu.Lock()
	f, remote, addr, local := s.agent, s.agentPath, s.agentAddr, s.agentLocal
	s.agentPath, s.agentAddr, s.agentLocal = "", "", ""
	s.mu.Unlock()
	if f == nil || remote == "" {
		return
	}
	if addr == "" {
		s.controlAgent(ctx, "cancel", remote, f.Local)
		return
	}
	// A Windows server: its .addr and .token are removed while the master
	// is up to do it, so no agent tries a port that is soon nobody's, or
	// another's.
	if err := removeAddrWith(ctx, s.OpenSFTP, remote); err != nil {
		s.Logf("%s: %v", s.Name, err)
	}
	// The mux finds a forward from a port the server picked by the spec it
	// was asked for, port 0, not by the port it was given.
	if _, err := s.controlAgent(ctx, "cancel", loopbackListen, local); err != nil {
		s.Logf("%s: %v", s.Name, err)
	}
}

// controlAgent runs one `ssh -O forward|cancel -R remote:local` and
// returns what it printed: for a forward from port 0, the port the server
// picked.
func (s *Session) controlAgent(ctx context.Context, op, remote, local string) (string, error) {
	spec := remote + ":" + local
	cmd := s.control(ctx, "-O", op, "-R", spec, "--", s.host)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	msg := strings.TrimSpace(stderr.String())
	// A cancel the mux cannot match exits 0, and says only that the
	// request failed.
	if err == nil && strings.Contains(msg, "request failed") {
		err = errors.New("request failed")
	}
	if err != nil {
		if msg == "" {
			msg = err.Error()
		}
		if op == "cancel" {
			return "", fmt.Errorf("cancel the forward of %s: %s", remote, msg)
		}
		return "", fmt.Errorf("the server refused to forward %s: %s", remote, msg)
	}
	return stdout.String(), nil
}

// errSocketTooLong is why sshd refused to forward the agent socket to
// remote, a path longer than a Unix socket path can be.
func errSocketTooLong(remote string) error {
	return fmt.Errorf("the socket path %s is %d bytes, longer than a Unix socket path can be on most systems (103 on macOS, 107 on Linux)", remote, len(remote))
}

// prepareAgentOverSFTP is the production prepareAgent: over an SFTP session
// on the master, it finds the home directory and readies the socket there.
func (s *Session) prepareAgentOverSFTP(ctx context.Context, fwd AgentForward) (string, error) {
	return prepareAgentWith(ctx, s.OpenSFTP, s.Name, fwd)
}

// prepareAgentWith readies the agent socket on the server called name over
// an SFTP session from open: it finds the home directory and readies the
// socket there, and returns its path.
func prepareAgentWith(ctx context.Context, open func(context.Context) (*SFTP, error), name string, fwd AgentForward) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	f, err := open(ctx)
	if err != nil {
		return "", err
	}
	defer f.Close()
	home, err := f.Client.Getwd()
	if err != nil {
		return "", fmt.Errorf("find the home directory on %s: %w", name, err)
	}
	probe, done, err := makeProbe(name, fwd.Own)
	if err != nil {
		return "", err
	}
	defer done()
	return PrepareAgentDir(f.Client, home, RuntimeRoot, fwd.Name, fwd.Own, probe, fwd.Token)
}

// makeProbe makes a file beside own, this machine's own socket, for one
// call, and returns its name and what removes it: the server called name
// is this machine only if it sees it too. Without it nothing tells this
// machine from another, and going on could remove this machine's own
// socket, or leave an address beside it, so it fails. With no own socket
// it makes none.
func makeProbe(name, own string) (probe string, done func(), err error) {
	if own == "" {
		return "", func() {}, nil
	}
	p, err := os.CreateTemp(filepath.Dir(own), ".probe-*")
	if err != nil {
		return "", nil, fmt.Errorf("make a file to tell %s from this machine: %w", name, err)
	}
	done = func() { os.Remove(p.Name()) }
	if err := p.Close(); err != nil {
		done()
		return "", nil, fmt.Errorf("make a file to tell %s from this machine: %w", name, err)
	}
	return filepath.Base(p.Name()), done, nil
}

// prepareAddrWith readies ~/.nearhost on the Windows server called name
// over an SFTP session from open, as PrepareAgentAddr does, for fwd's
// socket, and returns the address file's path. A server that is
// this machine, as a Windows laptop that adds itself is, is told by a
// probe as prepareAgentWith tells it: ErrThisMachine.
func prepareAddrWith(ctx context.Context, open func(context.Context) (*SFTP, error), name string, fwd AgentForward) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	f, err := open(ctx)
	if err != nil {
		return "", err
	}
	defer f.Close()
	home, err := f.Client.Getwd()
	if err != nil {
		return "", fmt.Errorf("find the home directory on %s: %w", name, err)
	}
	probe, done, err := makeProbe(name, fwd.Own)
	if err != nil {
		return "", err
	}
	defer done()
	return PrepareAgentAddr(f.Client, home, fwd.Name, fwd.Own, probe)
}

// writeAddrWith writes token and addr beside each other at addrPath over
// an SFTP session from open, as WriteAgentAddr does.
func writeAddrWith(ctx context.Context, open func(context.Context) (*SFTP, error), addrPath, addr, token string) error {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	f, err := open(ctx)
	if err != nil {
		return err
	}
	defer f.Close()
	return WriteAgentAddr(f.Client, addrPath, addr, token)
}

// removeAddrWith removes the address file at addrPath, and the token file
// beside it, over an SFTP session from open: the port they name is soon
// nobody's, or another account's, and no agent should send the token
// there.
func removeAddrWith(ctx context.Context, open func(context.Context) (*SFTP, error), addrPath string) error {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	f, err := open(ctx)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := removeIfThere(f.Client, addrPath); err != nil {
		return fmt.Errorf("remove the address %s: %w", addrPath, err)
	}
	tokenPath := strings.TrimSuffix(addrPath, ".addr") + ".token"
	if err := removeIfThere(f.Client, tokenPath); err != nil {
		return fmt.Errorf("remove the token %s: %w", tokenPath, err)
	}
	return nil
}

// PrepareAgentDir makes ~/.nearhost in home with mode 0700 if it is not
// there, and removes the socket called name in it, left by an earlier run of
// this install, so that sshd can bind it again. It returns the socket's
// path. Only that one socket is ever removed: the others are other installs'.
// When the server account has a private runtime directory under runRoot,
// the socket is made ready in a nearhost directory there instead, and its
// path returned, with a link to it at its place in ~/.nearhost; an empty
// runRoot uses none.
// When that path is own, this machine's own socket, and the server sees
// probe, a file the caller has made beside own on this machine, the server
// is this machine: the socket is left alone and ErrThisMachine returned. A
// server that reports probe not found is another machine with its home at
// the same path, and is readied as any other. Without a probe, or when the
// server cannot say, nothing is removed and an error returned.
// When token is not "", the socket's token file, its name with .token in
// place of .sock, is written in ~/.nearhost with mode 0600, holding the
// header that carries token; when it is "", that file is removed if there.
func PrepareAgentDir(c *sftp.Client, home, runRoot, name, own, probe, token string) (string, error) {
	dir, err := makeAgentDir(c, home, name)
	if err != nil {
		return "", err
	}
	sock := path.Join(dir, name)
	if err := checkOwn(c, dir, sock, own, probe); err != nil {
		return "", err
	}
	if err := removeIfThere(c, sock); err != nil {
		return "", fmt.Errorf("remove the old socket %s: %w", sock, err)
	}
	if err := writeAgentToken(c, path.Join(dir, agentFile(name, ".token")), token); err != nil {
		return "", err
	}
	run := privateRuntimeDir(c, home, runRoot)
	if run == "" {
		return sock, nil
	}
	dir = path.Join(run, "nearhost")
	if err := c.Mkdir(dir); err != nil {
		info, statErr := c.Lstat(dir)
		if statErr != nil || !info.IsDir() {
			return "", fmt.Errorf("make %s: %w", dir, err)
		}
	}
	if err := c.Chmod(dir, 0o700); err != nil {
		return "", fmt.Errorf("make %s private: %w", dir, err)
	}
	runSock := path.Join(dir, name)
	if err := removeIfThere(c, runSock); err != nil {
		return "", fmt.Errorf("remove the old socket %s: %w", runSock, err)
	}
	if err := c.Symlink(runSock, sock); err != nil {
		return "", fmt.Errorf("link %s to %s: %w", sock, runSock, err)
	}
	return runSock, nil
}

// checkOwn returns ErrThisMachine when sock, the socket's path on the
// server, is own, this machine's own socket, and the server sees probe in
// dir: the server is this machine. Only a probe the server does not have
// shows it is another machine; anything else could be this one, whose
// socket must stay, and is an error.
func checkOwn(c *sftp.Client, dir, sock, own, probe string) error {
	if !sameAgentSocket(sock, own) {
		return nil
	}
	if probe == "" {
		return fmt.Errorf("cannot tell whether the server is this machine: no probe")
	}
	_, err := c.Stat(path.Join(dir, probe))
	switch {
	case err == nil:
		return ErrThisMachine
	case !isNotExist(err):
		return fmt.Errorf("cannot tell whether the server is this machine: %w", err)
	}
	return nil
}

// sameAgentSocket reports whether remote, a socket's path as the server's
// SFTP names it, is own, this machine's own socket. On a Windows laptop
// own is C:\Users\…, which a Windows server's SFTP names /C:/Users/…, and
// Windows paths compare without case. A POSIX path compares as it is.
func sameAgentSocket(remote, own string) bool {
	if own == "" {
		return false
	}
	if remotepath.Drive(own) == "" {
		return remote == own
	}
	return remotepath.Drive(remote) != "" && strings.EqualFold(remotepath.ToSFTP(remote), remotepath.ToSFTP(own))
}

// makeAgentDir makes ~/.nearhost in home with mode 0700 if it is not
// there, and returns its path, once it has checked that name, the socket's,
// is a plain file name.
func makeAgentDir(c *sftp.Client, home, name string) (string, error) {
	if name == "" || strings.ContainsAny(name, "/\x00") || name == "." || name == ".." {
		return "", fmt.Errorf("agent socket name %q is not a file name", name)
	}
	dir := path.Join(home, AgentDir)
	if err := c.Mkdir(dir); err != nil {
		info, statErr := c.Stat(dir) // a symlink to a directory will do
		if statErr != nil || !info.IsDir() {
			return "", fmt.Errorf("make %s: %w", dir, err)
		}
	}
	if err := c.Chmod(dir, 0o700); err != nil {
		return "", fmt.Errorf("make %s private: %w", dir, err)
	}
	return dir, nil
}

// agentFile is the name of the socket called name with ext in place of
// .sock: its token file's, or on a Windows server its address file's.
func agentFile(name, ext string) string {
	return strings.TrimSuffix(name, ".sock") + ext
}

// PrepareAgentAddr readies ~/.nearhost in home on a Windows server, whose
// agents reach Nearhost on a forwarded loopback port: it makes the
// directory as PrepareAgentDir does, tells this machine by own and probe
// as it does, and removes the address and token files an earlier connect
// left, the address first: its port may now be another program's, or
// another account's, and no agent should send a token there meanwhile.
// It returns the address file's path, the socket name with .addr in place
// of .sock, for WriteAgentAddr once the server has picked the port.
func PrepareAgentAddr(c *sftp.Client, home, name, own, probe string) (string, error) {
	dir, err := makeAgentDir(c, home, name)
	if err != nil {
		return "", err
	}
	if err := checkOwn(c, dir, path.Join(dir, name), own, probe); err != nil {
		return "", err
	}
	addrPath := path.Join(dir, agentFile(name, ".addr"))
	if err := removeIfThere(c, addrPath); err != nil {
		return "", fmt.Errorf("remove the old address %s: %w", addrPath, err)
	}
	tokenPath := path.Join(dir, agentFile(name, ".token"))
	if err := removeIfThere(c, tokenPath); err != nil {
		return "", fmt.Errorf("remove the old token %s: %w", tokenPath, err)
	}
	return addrPath, nil
}

// WriteAgentAddr writes token, as writeAgentToken does, beside addrPath,
// then addr, the loopback address agents on a Windows server reach
// Nearhost on, and a newline to the file at addrPath. The token goes
// first, so an address is never there without its token; and as
// PrepareAgentAddr removed both, never a new token beside an old address.
func WriteAgentAddr(c *sftp.Client, addrPath, addr, token string) error {
	if err := writeAgentToken(c, strings.TrimSuffix(addrPath, ".addr")+".token", token); err != nil {
		return err
	}
	if err := writeAgentFile(c, addrPath, addr+"\n"); err != nil {
		return fmt.Errorf("write the address %s: %w", addrPath, err)
	}
	return nil
}

// writeAgentToken writes the token file at p, holding the header line
// that carries token, as curl reads headers from a file: so the token
// never shows on a command line. An empty token removes the file, if there
// is one.
func writeAgentToken(c *sftp.Client, p, token string) error {
	if token == "" {
		if err := removeIfThere(c, p); err != nil {
			return fmt.Errorf("remove the old token %s: %w", p, err)
		}
		return nil
	}
	if err := writeAgentFile(c, p, tokenHeader+": "+token+"\n"); err != nil {
		return fmt.Errorf("write the token %s: %w", p, err)
	}
	return nil
}

// writeAgentFile writes content to the file at p. It is written beside p,
// readable only by the account, and renamed into place, so the script
// never reads half of it.
func writeAgentFile(c *sftp.Client, p, content string) error {
	tmp := p + ".new"
	if err := removeIfThere(c, tmp); err != nil {
		return err
	}
	f, err := c.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL)
	if err != nil {
		return err
	}
	// The mode is set before anything is written: the server's umask
	// decides the mode a file is created with.
	err = f.Chmod(0o600)
	if err == nil {
		_, err = f.Write([]byte(content))
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		if err = c.PosixRename(tmp, p); err != nil {
			// An SFTP server without the posix-rename extension renames
			// only onto nothing.
			if rerr := removeIfThere(c, p); rerr == nil {
				err = c.Rename(tmp, p)
			}
		}
	}
	if err != nil {
		c.Remove(tmp)
		return err
	}
	return nil
}

// removeIfThere removes the file at p, a socket or a link, if there is one.
func removeIfThere(c *sftp.Client, p string) error {
	if err := c.Remove(p); err != nil && !isNotExist(err) && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// privateRuntimeDir is the runtime directory under root of the account
// that owns home, when it is a directory, not a link, that the account owns
// and only it can open; otherwise "". The server's environment is not seen
// over SFTP, so the account is told by its home's owner.
func privateRuntimeDir(c *sftp.Client, home, root string) string {
	if root == "" {
		return ""
	}
	h, err := c.Stat(home)
	if err != nil {
		return ""
	}
	owner, ok := h.Sys().(*sftp.FileStat)
	if !ok {
		return ""
	}
	dir := path.Join(root, strconv.FormatUint(uint64(owner.UID), 10))
	info, err := c.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0o077 != 0 {
		return ""
	}
	if st, ok := info.Sys().(*sftp.FileStat); !ok || st.UID != owner.UID {
		return ""
	}
	return dir
}
