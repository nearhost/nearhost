package testutil

import (
	"bufio"
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

// PasswordServerOptions says how a PasswordServer signs people in.
type PasswordServerOptions struct {
	// Password is the one password it takes.
	Password string
	// KeyboardOnly makes it ask through keyboard-interactive alone, with
	// Questions (one "Password: " when empty), and never take the password
	// method.
	KeyboardOnly bool
	Questions    []string
	// NoPassword makes it take neither method: it lets nobody in.
	NoPassword bool
	// Drop makes it close the connection as soon as a password arrives.
	Drop bool
	// FailCommand makes every command it runs exit 1, saying so on stderr.
	FailCommand bool
	// ThenPublicKey makes it take the right password as a partial success,
	// then ask for a public key, which it never takes.
	ThenPublicKey bool
	// SecondRound makes keyboard-interactive ask these questions after the
	// right password, as a second factor would; no answer passes.
	SecondRound []string
	// NoSessions makes it refuse every session once signed in.
	NoSessions bool
	// Delay holds every password this long before answering it.
	Delay time.Duration
	// EchoPassword makes a failing command quote the password it was
	// signed in with on stderr, as a careless server might.
	EchoPassword bool
	// ServerVersion is the version string it sends, such as
	// "SSH-2.0-OpenSSH_for_Windows_9.5"; empty is x/crypto/ssh's own.
	ServerVersion string
	// Reply, when set, answers every command with it instead of running
	// the command.
	Reply *CommandReply
}

// CommandReply is what a PasswordServer's command writes and how it exits.
type CommandReply struct {
	Stdout, Stderr string
	Status         int
}

// PasswordServer is an SSH server on a loopback port that takes one
// password, and runs the command a session asks for against Home, a remote
// home directory of the test's own. It records every password offered, and
// every command and the standard input it was given. It stops when the test
// ends.
type PasswordServer struct {
	Addr string
	Port int
	Key  ssh.Signer
	// Home is the remote account's home directory.
	Home string

	opts     PasswordServerOptions
	mu       sync.Mutex
	offered  []string
	commands []string
	stdins   []string
	conns    map[string]net.Conn
}

// StartPasswordServer starts a PasswordServer with an Ed25519 host key.
func StartPasswordServer(t *testing.T, opts PasswordServerOptions) *PasswordServer {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	key, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	s := &PasswordServer{Key: key, Home: t.TempDir(), opts: opts, conns: map[string]net.Conn{}}
	cfg := &ssh.ServerConfig{ServerVersion: opts.ServerVersion}
	cfg.AddHostKey(key)
	cfg.PublicKeyCallback = func(ssh.ConnMetadata, ssh.PublicKey) (*ssh.Permissions, error) {
		return nil, errors.New("no key is let in")
	}
	if !opts.NoPassword {
		if !opts.KeyboardOnly {
			cfg.PasswordCallback = func(meta ssh.ConnMetadata, pw []byte) (*ssh.Permissions, error) {
				return s.answer(meta, string(pw))
			}
		}
		cfg.KeyboardInteractiveCallback = func(meta ssh.ConnMetadata, client ssh.KeyboardInteractiveChallenge) (*ssh.Permissions, error) {
			// An empty round first, as some servers send.
			if _, err := client("", "", nil, nil); err != nil {
				return nil, err
			}
			qs := opts.Questions
			if len(qs) == 0 {
				qs = []string{"Password: "}
			}
			answers, err := client("", "", qs, make([]bool, len(qs)))
			if err != nil {
				return nil, err
			}
			if len(answers) == 0 {
				return nil, errors.New("no answer")
			}
			for _, a := range answers[1:] {
				if a != answers[0] {
					return nil, errors.New("answers differ")
				}
			}
			perms, err := s.answer(meta, answers[0])
			if err != nil || len(opts.SecondRound) == 0 {
				return perms, err
			}
			if _, err := client("", "", opts.SecondRound, make([]bool, len(opts.SecondRound))); err != nil {
				return nil, err
			}
			return nil, errors.New("wrong code")
		}
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go s.serve(conn, cfg)
		}
	}()
	s.Addr = ln.Addr().String()
	s.Port = ln.Addr().(*net.TCPAddr).Port
	return s
}

func (s *PasswordServer) answer(meta ssh.ConnMetadata, pw string) (*ssh.Permissions, error) {
	s.mu.Lock()
	s.offered = append(s.offered, pw)
	conn := s.conns[meta.RemoteAddr().String()]
	s.mu.Unlock()
	if s.opts.Drop && conn != nil {
		conn.Close()
		return nil, errors.New("dropped")
	}
	if s.opts.Delay > 0 {
		time.Sleep(s.opts.Delay)
	}
	if pw != s.opts.Password {
		return nil, errors.New("wrong password")
	}
	if s.opts.ThenPublicKey {
		return nil, &ssh.PartialSuccessError{Next: ssh.ServerAuthCallbacks{
			PublicKeyCallback: func(ssh.ConnMetadata, ssh.PublicKey) (*ssh.Permissions, error) {
				return nil, errors.New("no key is let in")
			},
		}}
	}
	return nil, nil
}

// Offered is every password the server was given, in order.
func (s *PasswordServer) Offered() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.offered...)
}

// Commands is every command a session ran, in order.
func (s *PasswordServer) Commands() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.commands...)
}

// Stdins is the standard input of every command, in order.
func (s *PasswordServer) Stdins() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.stdins...)
}

func (s *PasswordServer) serve(conn net.Conn, cfg *ssh.ServerConfig) {
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(20 * time.Second))
	s.mu.Lock()
	s.conns[conn.RemoteAddr().String()] = conn
	s.mu.Unlock()
	sc, chans, reqs, err := ssh.NewServerConn(conn, cfg)
	if err != nil {
		return
	}
	defer sc.Close()
	go ssh.DiscardRequests(reqs)
	for nc := range chans {
		if nc.ChannelType() != "session" || s.opts.NoSessions {
			nc.Reject(ssh.UnknownChannelType, "sessions only")
			continue
		}
		ch, creqs, err := nc.Accept()
		if err != nil {
			return
		}
		go s.session(ch, creqs)
	}
}

func (s *PasswordServer) session(ch ssh.Channel, reqs <-chan *ssh.Request) {
	defer ch.Close()
	for req := range reqs {
		if req.Type != "exec" {
			req.Reply(false, nil)
			continue
		}
		var payload struct{ Command string }
		if err := ssh.Unmarshal(req.Payload, &payload); err != nil {
			req.Reply(false, nil)
			return
		}
		req.Reply(true, nil)
		stdin, _ := io.ReadAll(ch)
		s.mu.Lock()
		s.commands = append(s.commands, payload.Command)
		s.stdins = append(s.stdins, string(stdin))
		s.mu.Unlock()
		status := s.run(payload.Command, stdin, ch, ch.Stderr())
		var b [4]byte
		binary.BigEndian.PutUint32(b[:], uint32(status))
		ch.SendRequest("exit-status", false, b[:])
		return
	}
}

// run runs command against Home: with Reply when there is one, with sh
// where there is one, and otherwise (Windows) by doing what the install
// command does.
func (s *PasswordServer) run(command string, stdin []byte, stdout, stderr io.Writer) int {
	if r := s.opts.Reply; r != nil {
		io.WriteString(stdout, r.Stdout)
		io.WriteString(stderr, r.Stderr)
		return r.Status
	}
	if s.opts.FailCommand {
		io.WriteString(stderr, "sh: cannot create authorized_keys: Read-only file system\n")
		if s.opts.EchoPassword {
			offered := s.Offered()
			if len(offered) > 0 {
				io.WriteString(stderr, "signed in with "+offered[len(offered)-1]+"\n")
			}
		}
		return 1
	}
	if sh, err := exec.LookPath("sh"); err == nil && runtime.GOOS != "windows" {
		cmd := exec.Command(sh, "-c", command)
		cmd.Dir = s.Home
		cmd.Env = []string{"HOME=" + s.Home, "PATH=" + os.Getenv("PATH")}
		cmd.Stdin = bytes.NewReader(stdin)
		cmd.Stderr = stderr
		if err := cmd.Run(); err != nil {
			var exit *exec.ExitError
			if errors.As(err, &exit) {
				return exit.ExitCode()
			}
			return 127
		}
		return 0
	}
	line, _, _ := strings.Cut(string(stdin), "\n")
	if line == "" {
		return 1
	}
	dir := filepath.Join(s.Home, ".ssh")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return 1
	}
	path := filepath.Join(dir, "authorized_keys")
	if f, err := os.Open(path); err == nil {
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			if sc.Text() == line {
				f.Close()
				return 0
			}
		}
		f.Close()
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		return 1
	}
	defer f.Close()
	if _, err := io.WriteString(f, line+"\n"); err != nil {
		return 1
	}
	return 0
}
