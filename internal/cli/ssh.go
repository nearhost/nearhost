package cli

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/pkg/sftp"

	"github.com/nearhost/nearhost/internal/config"
	"github.com/nearhost/nearhost/internal/discovery"
	"github.com/nearhost/nearhost/internal/remotepath"
	"github.com/nearhost/nearhost/internal/report"
	"github.com/nearhost/nearhost/internal/setup"
	"github.com/nearhost/nearhost/internal/transport"
)

// sshClient says which OpenSSH client the commands run. The zero value is the
// ssh on PATH, found once and run by its path after (transport.SSHCommand);
// tests point it at a fake.
type sshClient struct {
	path string
	env  []string
	// runDirParent is where a private session makes its run directory; ""
	// is shortTempDir(). Tests point it at a directory they can look in.
	runDirParent string
}

const (
	// checkTimeout bounds the connectivity check, which itself gives ssh ten
	// seconds to connect.
	checkTimeout = 15 * time.Second
	// remoteOpenTimeout bounds connecting to a server and opening SFTP on it.
	remoteOpenTimeout = 30 * time.Second
	// sshWaitDelay bounds the wait for an ssh that was stopped. The command of a
	// Match exec that hangs outlives it and holds its stderr.
	sshWaitDelay = 5 * time.Second
)

func (c sshClient) session(srv config.Server, runDir string) transport.Transport {
	return transport.New(transport.Config{Name: srv.Name, Host: srv.SSHHost, RunDir: runDir, SSHPath: c.path, Env: c.env})
}

// check reports whether ssh reaches srv without prompting. A refusal is a
// *transport.CheckError carrying what ssh printed.
func (c sshClient) check(ctx context.Context, srv config.Server) error {
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	return c.session(srv, "").Check(ctx)
}

// version runs `ssh -V` and returns the first line it prints, which ssh
// writes on stderr.
func (c sshClient) version(ctx context.Context) (string, error) {
	cmd := transport.SSHCommand(ctx, c.path, c.env, "-V")
	out, err := cmd.CombinedOutput()
	line, _, _ := strings.Cut(strings.TrimSpace(string(out)), "\n")
	line = strings.TrimSpace(line)
	if err != nil && line == "" {
		return "", err
	}
	return line, nil
}

// config runs `ssh -G` for host and returns what it prints. It connects to
// nothing.
func (c sshClient) config(ctx context.Context, host string) (string, error) {
	cmd := transport.SSHCommand(ctx, c.path, c.env, "-G", "--", host)
	cmd.WaitDelay = sshWaitDelay
	out, err := cmd.Output()
	return string(out), err
}

// sshHint says how to repair access to host, in one line; then is what to
// do afterwards. It is a doctor row's one-line fix, the `fix` of doctor's
// JSON, and the text of sshFailure, which clients have always shown; the
// steps (sshStep) put the command on a line of its own.
func sshHint(host, then string) string {
	return fmt.Sprintf("run `ssh %s` once in a terminal to fix access, then %s", host, then)
}

// sshStep is the step that repairs access to host: ssh run once in a
// terminal, where it can ask what it needs.
func sshStep(host string) report.Step {
	return report.Step{Text: "Fix access by running ssh once in a terminal:", Command: "ssh " + host}
}

// knownHostsEntryOf asks `ssh -G` for the name known_hosts holds sshHost
// under, and falls back to the host as written when ssh cannot say.
func (c sshClient) knownHostsEntryOf(ctx context.Context, sshHost string) string {
	out, err := c.config(ctx, sshHost)
	if err != nil {
		out = ""
	}
	return setup.ParseSSHConfig(out, sshHost).KnownHostsEntry()
}

// sshFailureFor is the error of ssh refusing to reach host with err, whose
// words, ssh's own, are quoted as they came. Its code is what those words
// say went wrong (setup.SSHFailureCode): ssh.host-key-unknown,
// ssh.host-key-changed, ssh.auth-failed or ssh.unreachable. then is what
// to do once access is fixed. Its text stays what it was before messages,
// which the interface and the agent API show as it is: the message is what
// it wraps, which the terminal renders.
// entry is the known_hosts entry to remove when the host's key has changed.
func sshFailureFor(host, entry, then string, err error) error {
	text := err.Error()
	var refused *transport.CheckError
	if errors.As(err, &refused) {
		text = refused.Stderr
	}
	m := report.Errorf(setup.SSHFailureCode(text), "ssh %s failed.", host)
	m.Quote(strings.Split(strings.TrimSpace(text), "\n")...)
	if m.Code == report.SSHHostKeyChanged {
		m.Because("The server's key is not the one this machine saw before.")
		m.Step("If the change is expected, remove the old key, then check again:", "ssh-keygen -R "+entry)
	} else {
		m.Fix = append(m.Fix, sshStep(host))
	}
	m.Then("Then "+then+".").With("host", host).Wrap(err)
	return sshRefused{m: m, text: fmt.Sprintf("%v; %s", err, sshHint(host, then))}
}

// sshRefused is a message whose error text is the one it had before
// messages, for the readers that show the text alone.
type sshRefused struct {
	m    *report.Message
	text string
}

func (e sshRefused) Error() string { return e.text }
func (e sshRefused) Unwrap() error { return e.m }

// shortTempDir is where a private run directory goes. A Unix socket path
// holds 104 bytes on macOS, of which OpenSSH needs 17 beyond the control
// path while it binds, and the usual temporary directory there
// (/var/folders/...) already takes about fifty. /tmp exists on macOS and
// Linux alike. Windows has no /tmp, which would name \tmp on the current
// drive, and its sessions bind no control socket, so the usual temporary
// directory serves there.
func shortTempDir() string {
	if runtime.GOOS == "windows" {
		return os.TempDir()
	}
	return "/tmp"
}

// privateSession returns a session to srv with a run directory of its own,
// that directory's path, and a function that stops the session and removes the
// directory. The directory is created for this one session, readable by this
// user only, and its socket has a fixed short name: the path does not grow
// with the server's name.
func (c sshClient) privateSession(srv config.Server) (transport.Transport, string, func() error, error) {
	parent := c.runDirParent
	if parent == "" {
		parent = shortTempDir()
	}
	runDir, err := os.MkdirTemp(parent, "nh-")
	if err != nil {
		return nil, "", nil, fmt.Errorf("create run directory: %w", err)
	}
	// Its ssh stays in this process's group, so the terminal's Ctrl-C reaches
	// it as well. `add` ends the session itself on a first interrupt; a
	// second one ends `add` on the spot, and this ssh ends with it.
	sess := transport.New(transport.Config{Name: "add", Host: srv.SSHHost, RunDir: runDir, SSHPath: c.path, Env: c.env, Foreground: true})
	return sess, runDir, func() error {
		sess.Stop()
		return os.RemoveAll(runDir)
	}, nil
}

// checkAgents forwards a socket of its own to ~/.nearhost on srv, as a
// session of `nearhost` does for coding agents, and takes it down again. A
// Windows server gets a loopback port instead, which loopback reports. It
// returns why the server refused, when it did. The socket has a name no
// install uses, so a running `nearhost` keeps its own.
func (c sshClient) checkAgents(ctx context.Context, srv config.Server) (loopback bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	sess, runDir, end, err := c.privateSession(srv)
	if err != nil {
		return false, err
	}
	defer end()
	name := doctorSocketName()
	// Nothing listens on the loopback port either: the check asks only
	// whether the server takes the forward.
	sess.SetAgentForward(transport.AgentForward{Name: name, Local: doctorAgentLocal(runDir),
		Loopback: func() (string, string, error) { return "127.0.0.1:1", "", nil }})
	sess.Start()
	if err := connectOnce(ctx, sess); err != nil {
		return false, err
	}
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for {
		h := sess.Health()
		switch {
		case h.AgentErr != "":
			return false, &transport.AgentError{Problem: h.AgentProblem, Msg: h.AgentErr, Loopback: h.AgentLoopback}
		case h.AgentAddr != "":
			// A Windows server's address file and token stay when the
			// forward ends: remove them while the connection is up.
			if files, err := sess.OpenSFTP(ctx); err == nil {
				removeDoctorAddr(files.Client, h.AgentPath)
				files.Close()
			}
			return true, nil
		case h.AgentPath != "":
			// sshd leaves the socket behind when the forward ends: remove it
			// while the connection is up.
			if files, err := sess.OpenSFTP(ctx); err == nil {
				removeDoctorSocket(files.Client, h.AgentPath, name)
				files.Close()
			}
			return false, nil
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-tick.C:
		}
	}
}

// removeDoctorAddr removes the doctor's address file at addr on a Windows
// server, and the token file beside it. It removes nothing else.
func removeDoctorAddr(c *sftp.Client, addr string) {
	c.Remove(addr)
	c.Remove(strings.TrimSuffix(addr, ".addr") + ".token")
}

// removeDoctorSocket removes the doctor's socket at path on the server, and
// the link called name to it in ~/.nearhost that a socket in the runtime
// directory has. It removes nothing else, and what it cannot remove it
// leaves.
func removeDoctorSocket(c *sftp.Client, socket, name string) {
	c.Remove(socket)
	if home, err := c.Getwd(); err == nil {
		if link := path.Join(home, transport.AgentDir, name); link != socket {
			c.Remove(link)
		}
	}
}

// doctorSocketName is a socket name as long as an install's, so the check
// meets the same path limit, that no install has: ids never hold a 0.
func doctorSocketName() string {
	b := make([]byte, 3)
	rand.Read(b)
	return "0" + fmt.Sprintf("%x", b)[1:] + ".sock"
}

// connectOnce waits for sess, which has just been started, to connect. A
// session keeps trying after a failure; a one-off command has no use for
// that, so this returns what ssh printed on the first attempt that failed, as
// a *transport.CheckError.
func connectOnce(ctx context.Context, sess transport.Transport) error {
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for {
		if sess.Status() == transport.StatusConnected {
			return nil
		}
		// A new session has no last error until an attempt fails.
		if msg := sess.LastError(); msg != "" {
			return &transport.CheckError{Host: sess.Host(), Stderr: msg}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
	}
}

// openRemote opens projectPath on srv for reading over SFTP, on an SSH
// connection of its own that the returned function ends. It also returns the
// directory it opened, as projectPathOn finds it. The connection also ends,
// and its run directory goes, when ctx does: a read that waits on the server
// then fails at once.
func (c sshClient) openRemote(ctx context.Context, srv config.Server, projectPath string) (discovery.FileReader, string, func() error, error) {
	files, err := c.openServer(ctx, srv, "add the project again")
	if err != nil {
		return nil, "", nil, err
	}
	end := endWithContext(ctx, files.close)
	resolved, err := files.resolve(projectPath)
	if err != nil {
		return nil, "", nil, errors.Join(err, end())
	}
	return files.reader(resolved), resolved, end, nil
}

// openRemoteWritable is openRemote for a command that also writes into the
// project, as export writes its .nearhostrc: the writer goes through the same
// SFTP client as the reader, so both see the same directory on one
// connection.
func (c sshClient) openRemoteWritable(ctx context.Context, srv config.Server, projectPath string) (discovery.FileReader, transport.FileWriter, string, func() error, error) {
	files, err := c.openServer(ctx, srv, "export the project again")
	if err != nil {
		return nil, nil, "", nil, err
	}
	resolved, err := files.resolve(projectPath)
	if err != nil {
		return nil, nil, "", nil, errors.Join(err, files.close())
	}
	return files.reader(resolved), files.client.Writer(resolved), resolved, files.close, nil
}

// openServer opens srv's files over SFTP, on an SSH connection of its own
// that closing the handle ends. When the server refuses the connection, the
// error says how to fix access and then what to do, as then says. It runs no
// command on the server, not even to test the connection (an account may be
// allowed SFTP and nothing else). Opening writes nothing there, but the
// handle can write: export writes a project's .nearhostrc through it.
//
// The connection uses a private run directory. A session takes over whatever
// master it finds on its control socket, so sharing the directory of a
// running `nearhost up` would cut that one off.
func (c sshClient) openServer(ctx context.Context, srv config.Server, then string) (*sftpFiles, error) {
	sess, _, end, err := c.privateSession(srv)
	if err != nil {
		return nil, err
	}
	fail := func(err error) (*sftpFiles, error) {
		return nil, errors.Join(err, end())
	}

	sess.Start()
	ctx, cancel := context.WithTimeout(ctx, remoteOpenTimeout)
	defer cancel()
	if err := connectOnce(ctx, sess); err != nil {
		var refused *transport.CheckError
		if errors.As(err, &refused) {
			var entry string
			if setup.SSHFailureCode(refused.Stderr) == report.SSHHostKeyChanged {
				entry = c.knownHostsEntryOf(ctx, srv.SSHHost)
			} else {
				entry = setup.ParseSSHConfig("", srv.SSHHost).KnownHostsEntry()
			}
			return fail(sshFailureFor(srv.SSHHost, entry, then, err))
		}
		return fail(fmt.Errorf("connect to %s: %w", srv.SSHHost, err))
	}
	client, err := sess.OpenSFTP(ctx)
	if err != nil {
		return fail(err)
	}
	// The home directory is where the SFTP server starts.
	localHome, _ := os.UserHomeDir()
	return &sftpFiles{client: client, end: end, server: srv.Name, localHome: localHome}, nil
}

// projectPathOn works out which directory on a server the path given to add
// means. "~" and "~/..." are under the home directory there, and so is
// "~\..." when that home is a Windows drive path; there both separators
// work, while on a POSIX home a backslash stays part of a name and "~\..."
// is errTildeBackslash. A Windows drive path is taken in the form the
// server's SFTP uses (/C:/x). An
// absolute path under this machine's home that is not a directory on the
// server is taken under the server's home instead, when that is one: the
// shell expanded an unquoted ~ before add saw it. Otherwise the path is
// returned as given.
func projectPathOn(given, localHome string, remoteHome func() (string, error), isDir func(string) bool) (string, error) {
	if _, ok := remotepath.ExpandHome(given, ""); ok {
		home, err := remoteHome()
		if err != nil {
			return "", err
		}
		if remotepath.Drive(home) != "" {
			expanded, _ := remotepath.ExpandHome(given, home)
			return expanded, nil
		}
		if strings.HasPrefix(given, `~\`) {
			return "", errTildeBackslash
		}
		return path.Join(home, given[1:]), nil
	}
	if remotepath.Drive(given) != "" {
		return remotepath.ToSFTP(given), nil
	}
	rel, under := strings.CutPrefix(given, strings.TrimSuffix(localHome, "/")+"/")
	if localHome == "" || !under || isDir(given) {
		return given, nil
	}
	if home, err := remoteHome(); err == nil {
		if candidate := path.Join(home, rel); isDir(candidate) {
			return candidate, nil
		}
	}
	return given, nil
}

// endWithContext returns end, made to run once, and runs it when ctx ends
// before the caller calls it. A call made while that run is under way waits
// for it and returns what it returned, so once the caller's call returns the
// connection has ended and its run directory is gone either way.
func endWithContext(ctx context.Context, end func() error) func() error {
	once := sync.OnceValue(end)
	stop := context.AfterFunc(ctx, func() { once() })
	return func() error {
		stop()
		return once()
	}
}

// errTildeBackslash is projectPathOn's answer to ~\x on a server whose home
// is a POSIX path, where a backslash is part of a name and not a separator.
var errTildeBackslash = errors.New(`~\ is the home folder only on a Windows server`)
