// Command fakessh is a fake OpenSSH client for nearhost tests. It records its
// arguments to $FAKE_SSH_LOG and simulates the flags nearhost uses; the
// FAKE_SSH_* variables steer it, each read only when it is set. Tests build
// it with testutil.FakeSSH.
//
// A master (-N -M -S sock host) creates its socket and stays up until the
// socket is removed, `-O exit` asks it to, or it gets TERM or INT. It polls
// every 0.1 s, as the shell script it replaces did.
//
// A plain process (-N with neither -M nor -S) acts as a per-process ssh: it
// listens on each -L (failing those the FAKE_SSH_FORWARD_FAIL* variables
// name, as an `-O forward` does), reports each -R, with the port a -R from
// 127.0.0.1:0 was given, serves SOCKS5 on each -D as ssh's dynamic
// forward does, and stays up until it is killed or a file named for its pid
// appears in $FAKE_SSH_DROP_DIR. An `-O forward -D` has a child serve
// SOCKS5 there for as long as the master is up. `-G
// host` prints the configuration and exits before anything else. A -R whose
// local half is a Windows path (C:\...) is logged, then rejected before any
// connection, as OpenSSH, which splits the spec at its colons, rejects it.
package main

import (
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

func main() {
	os.Exit(run(os.Args[1:]))
}

// run does what ssh with args would do in the test and returns the exit
// status. A master that is signalled exits from its signal handler, and an
// SFTP subsystem request may replace this process with the SFTP server.
func run(args []string) int {
	if len(args) == 2 && args[0] == holdStderrArg {
		return holdStderr(args[1])
	}
	if len(args) == 2 && args[0] == socksArg {
		return serveSocksFor(args[1])
	}
	parentGone := watchParent()
	// $FAKE_SSH_OUTLIVE_PARENT keeps it up when its parent ends, as a real
	// ssh would be, for tests of what ends it then.
	if os.Getenv("FAKE_SSH_OUTLIVE_PARENT") != "" {
		parentGone = func() bool { return false }
	}
	all := strings.Join(args, " ")
	if hasArg(args, "-G") {
		return printConfig(args[len(args)-1])
	}
	appendLine(os.Getenv("FAKE_SSH_LOG"), all)
	// $FAKE_SSH_PGID_LOG gets one line per invocation: this process's group,
	// then argv.
	if p := os.Getenv("FAKE_SSH_PGID_LOG"); p != "" {
		appendLine(p, fmt.Sprintf("%d %s", pgid(), all))
	}
	if spec := windowsRForward(args); spec != "" {
		fmt.Fprintf(os.Stderr, "Bad remote forwarding specification '%s'\n", spec)
		return 255
	}

	sock, mode, larg, rarg, darg, last, master := "", "", "", "", "", "", false
	prev := ""
	var lforwards, rforwards, dforwards []string
	plain := hasArg(args, "-N") && !hasArg(args, "-M") && !hasArg(args, "-S")
	for _, a := range args {
		switch prev {
		case "-S":
			sock = a
		case "-O":
			mode = a
		case "-L":
			larg = a
			lforwards = append(lforwards, a)
		case "-R":
			rarg = a
			rforwards = append(rforwards, a)
		case "-D":
			darg = a
			dforwards = append(dforwards, a)
		}
		if a == "-M" {
			master = true
		}
		prev = a
		last = a
	}

	// While the file named by $FAKE_SSH_MASTER_DOWN exists, every master
	// fails with a refused connection; with $FAKE_SSH_MASTER_DOWN_HOST set,
	// only the masters for that host do.
	downHost := os.Getenv("FAKE_SSH_MASTER_DOWN_HOST")
	if f := os.Getenv("FAKE_SSH_MASTER_DOWN"); f != "" && (master || plain) && exists(f) && (downHost == "" || last == downHost) {
		fmt.Fprintf(os.Stderr, "ssh: connect to host %s port 22: Connection refused\n", last)
		return 255
	}
	// A master or a plain process also starts the $FAKE_SSH_STDERR_HOLDER
	// child, as one that ran a ProxyCommand would have, before it says
	// anything: the child holds its stderr however it ends.
	if hold := os.Getenv("FAKE_SSH_STDERR_HOLDER"); hold != "" && (master || plain) {
		if err := startStderrHolder(hold); err != nil {
			fmt.Fprintf(os.Stderr, "fake ssh: stderr holder: %v\n", err)
			return 255
		}
	}
	// A master for $FAKE_SSH_AUTH_FAIL_HOST waits while the file named by
	// $FAKE_SSH_AUTH_HOLD exists. Then that host, and every host while the
	// file named by $FAKE_SSH_AUTH_FAIL_FILE exists, fails authentication.
	authFail := os.Getenv("FAKE_SSH_AUTH_FAIL") != ""
	if host := os.Getenv("FAKE_SSH_AUTH_FAIL_HOST"); host != "" && last == host {
		if hold := os.Getenv("FAKE_SSH_AUTH_HOLD"); hold != "" && (master || plain) {
			for exists(hold) {
				time.Sleep(50 * time.Millisecond)
			}
		}
		authFail = true
	}
	if f := os.Getenv("FAKE_SSH_AUTH_FAIL_FILE"); f != "" && exists(f) {
		authFail = true
	}
	// With -v, a connection of its own says first, on stderr, the software
	// $FAKE_SSH_SOFTWARE names, as ssh does once the server announces it.
	// Unset, it says nothing, as for a server that never answers.
	if sw := os.Getenv("FAKE_SSH_SOFTWARE"); sw != "" && hasArg(args, "-v") && hasArg(args, "ControlPath=none") {
		fmt.Fprintf(os.Stderr, "debug1: Remote protocol version 2.0, remote software version %s\n", sw)
	}
	// $FAKE_SSH_SLOW_SHELL is how long the connectivity check's command
	// takes, as a shell slow to start does.
	if d, err := time.ParseDuration(os.Getenv("FAKE_SSH_SLOW_SHELL")); err == nil && last == "exit" {
		time.Sleep(d)
	}
	// $FAKE_SSH_CHECK_REFUSE is the message of a server that refuses to run
	// the connectivity check's command.
	if msg := os.Getenv("FAKE_SSH_CHECK_REFUSE"); msg != "" && last == "exit" {
		fmt.Fprintln(os.Stderr, msg)
		return 1
	}
	// $FAKE_SSH_SFTP_SERVER is an sftp-server that serves the SFTP subsystem,
	// from the directory $FAKE_SSH_SFTP_HOME when that is set.
	// $FAKE_SSH_STDERR_HOLDER names a file: while it exists, a child of
	// this process holds its stderr open and outlives it, as a ProxyCommand
	// or ProxyJump child of ssh can.
	if server := os.Getenv("FAKE_SSH_SFTP_SERVER"); server != "" && last == "sftp" {
		if hold := os.Getenv("FAKE_SSH_STDERR_HOLDER"); hold != "" {
			if err := startStderrHolder(hold); err != nil {
				fmt.Fprintf(os.Stderr, "fake ssh: stderr holder: %v\n", err)
				return 255
			}
		}
		// It is read-only unless $FAKE_SSH_SFTP_WRITE is set.
		argv := []string{server}
		if os.Getenv("FAKE_SSH_SFTP_WRITE") == "" {
			argv = append(argv, "-R")
		}
		if home := os.Getenv("FAKE_SSH_SFTP_HOME"); home != "" {
			argv = append(argv, "-d", home)
		}
		// $FAKE_SSH_SFTP_HOLD names a file: with it set, the subsystem stops
		// answering at the first read of a file (see serveUntilRead).
		if hold := os.Getenv("FAKE_SSH_SFTP_HOLD"); hold != "" {
			return serveUntilRead(argv, hold, parentGone)
		}
		return execServer(argv)
	}

	switch mode {
	case "check":
		if exists(sock) {
			return 0
		}
		fmt.Fprintf(os.Stderr, "Control socket connect(%s): No such file or directory\n", sock)
		return 255
	case "forward":
		if darg != "" {
			return dynamicForward(sock, darg)
		}
		return forward(sock, larg, rarg)
	case "cancel":
		// Wait for as long as the file named by $FAKE_SSH_CANCEL_WAIT exists.
		if f := os.Getenv("FAKE_SSH_CANCEL_WAIT"); f != "" {
			for exists(f) {
				time.Sleep(50 * time.Millisecond)
			}
		}
		// Fail while the file named by $FAKE_SSH_CANCEL_FAIL exists.
		if f := os.Getenv("FAKE_SSH_CANCEL_FAIL"); f != "" && exists(f) {
			fmt.Fprintln(os.Stderr, "mux_client_forward: forwarding request failed")
			return 255
		}
		// A remote forward from a port the server picked is cancelled, as
		// the real mux does it, by naming port 0 again: one that names the
		// port it was given matches no forward, and the mux client says so
		// yet exits 0.
		if strings.HasPrefix(rarg, "127.0.0.1:") && !strings.HasPrefix(rarg, dynamicRForward) {
			fmt.Fprintln(os.Stderr, "mux_client_forward: forwarding request failed: port not forwarded")
			fmt.Fprintln(os.Stderr, "muxclient: master cancel forward request failed")
		}
		return 0
	case "exit":
		os.Remove(sock)
		touch(sock + ".exit")
		return 0
	}

	if authFail {
		// $FAKE_SSH_FLOOD=<n> writes n lines of a refused channel first, as
		// a master does for each request to a forward whose server is down.
		floodStderr("", os.Getenv("FAKE_SSH_FLOOD"))
		fmt.Fprintln(os.Stderr, "user@host: Permission denied (publickey).")
		floodStderr("debug1: chatter", os.Getenv("FAKE_SSH_TRAILING"))
		return 255
	}
	if os.Getenv("FAKE_SSH_HOSTKEY_FAIL") != "" {
		fmt.Fprintln(os.Stderr, "Offending ECDSA key in /home/u/.ssh/known_hosts:3")
		fmt.Fprintln(os.Stderr, "Host key verification failed.")
		return 255
	}

	// $FAKE_SSH_ALTERNATE_FILE makes plain launches alternate between an
	// authentication failure and a plain connection failure, starting with
	// the former, as $FAKE_SSH_ALTERNATE does for masters; the file it
	// names exists while the next one is to be the connection failure.
	if f := os.Getenv("FAKE_SSH_ALTERNATE_FILE"); f != "" && plain {
		if exists(f) {
			os.Remove(f)
			fmt.Fprintln(os.Stderr, "ssh: connect to host mini port 22: Connection refused")
			return 255
		}
		touch(f)
		fmt.Fprintln(os.Stderr, "user@host: Permission denied (publickey).")
		return 255
	}

	if plain {
		return runPlain(last, lforwards, rforwards, dforwards, hasArg(args, "ExitOnForwardFailure=yes"), parentGone)
	}

	// The probe for a Windows server: ssh ... host uname -s. It prints
	// $FAKE_SSH_UNAME, or Linux; $FAKE_SSH_UNAME_REFUSE is what a server
	// that cannot run it says, on stderr, with a failure.
	if len(args) >= 2 && last == "-s" && args[len(args)-2] == "uname" {
		if msg := os.Getenv("FAKE_SSH_UNAME_REFUSE"); msg != "" {
			fmt.Fprintln(os.Stderr, msg)
			return 1
		}
		if u := os.Getenv("FAKE_SSH_UNAME"); u != "" {
			fmt.Println(u)
		} else {
			fmt.Println("Linux")
		}
		return 0
	}

	// BatchMode connectivity check: ssh ... host true
	if last == "exit" {
		return 0
	}

	// $FAKE_SSH_ALTERNATE makes master launches alternate between an
	// authentication failure and a plain connection failure, starting with the
	// former.
	if os.Getenv("FAKE_SSH_ALTERNATE") != "" && last != "sftp" {
		if exists(sock + ".odd") {
			os.Remove(sock + ".odd")
			fmt.Fprintln(os.Stderr, "ssh: connect to host mini port 22: Connection refused")
			return 255
		}
		touch(sock + ".odd")
		fmt.Fprintln(os.Stderr, "user@host: Permission denied (publickey).")
		return 255
	}

	// Without $FAKE_SSH_SFTP_SERVER the SFTP subsystem is not simulated.
	if last == "sftp" {
		fmt.Fprintln(os.Stderr, "fake ssh: sftp not supported")
		return 1
	}

	// $FAKE_SSH_HANG makes the master stall without ever creating its socket;
	// it leaves when asked to exit (-O exit drops $sock.exit) or when killed.
	if os.Getenv("FAKE_SSH_HANG") != "" {
		os.Remove(sock + ".exit")
		for !exists(sock + ".exit") {
			if parentGone() {
				return 255
			}
			time.Sleep(100 * time.Millisecond)
		}
		return 0
	}

	// $FAKE_SSH_FLAKY_ONCE=<seconds> makes the first master die after that
	// long.
	if s := os.Getenv("FAKE_SSH_FLAKY_ONCE"); s != "" && !exists(sock+".flaked") {
		touch(sock + ".flaked")
		// $FAKE_SSH_EARLY_LINE is written before the socket exists.
		if l := os.Getenv("FAKE_SSH_EARLY_LINE"); l != "" {
			fmt.Fprintln(os.Stderr, l)
		}
		touch(sock)
		secs, _ := strconv.ParseFloat(s, 64)
		deadline := time.Now().Add(time.Duration(secs * float64(time.Second)))
		for time.Now().Before(deadline) {
			if parentGone() {
				return 255
			}
			time.Sleep(min(50*time.Millisecond, time.Until(deadline)))
		}
		os.Remove(sock)
		// $FAKE_SSH_LATE_LINE is written once the master has connected.
		if l := os.Getenv("FAKE_SSH_LATE_LINE"); l != "" {
			fmt.Fprintln(os.Stderr, l)
		}
		// $FAKE_SSH_EXIT_FLOOD=<n> makes it exit after n refused-channel
		// lines and nothing else.
		if os.Getenv("FAKE_SSH_EXIT_FLOOD") != "" {
			floodStderr("", os.Getenv("FAKE_SSH_EXIT_FLOOD"))
			return 255
		}
		fmt.Fprintln(os.Stderr, "client_loop: send disconnect: Broken pipe")
		return 255
	}

	// Master mode: create the socket and stay up until it is removed. TERM
	// and INT remove it and end the master cleanly.
	touch(sock)
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGTERM, os.Interrupt)
	go func() {
		<-signals
		os.Remove(sock)
		os.Exit(0)
	}()
	for exists(sock) {
		if parentGone() {
			return 255
		}
		time.Sleep(100 * time.Millisecond)
	}
	return 0
}

// hasArg reports whether args holds want as an argument.
func hasArg(args []string, want string) bool {
	for _, a := range args {
		if a == want {
			return true
		}
	}
	return false
}

// windowsPath matches a path that starts with a Windows drive.
var windowsPath = regexp.MustCompile(`^[A-Za-z]:[\\/]`)

// windowsRForward returns the first -R in args whose local half is a
// Windows path, or "".
func windowsRForward(args []string) string {
	for i, a := range args[:max(0, len(args)-1)] {
		if a != "-R" {
			continue
		}
		if _, local, _ := strings.Cut(args[i+1], ":"); windowsPath.MatchString(local) {
			return args[i+1]
		}
	}
	return ""
}

// printConfig answers `ssh -G host`: the host name, then the lines of
// $FAKE_SSH_G_CONFIG, where a hostname line takes the place of the first.
// It makes no connection. $FAKE_SSH_G_FAIL makes it fail instead, with
// that as its message.
func printConfig(host string) int {
	if msg := os.Getenv("FAKE_SSH_G_FAIL"); msg != "" {
		fmt.Fprintln(os.Stderr, msg)
		return 255
	}
	if configHostname() == "" {
		fmt.Printf("hostname %s\n", host)
	}
	if cfg := os.Getenv("FAKE_SSH_G_CONFIG"); cfg != "" {
		for _, line := range strings.Split(cfg, "\n") {
			fmt.Println(line)
		}
	}
	return 0
}

// configHostname is the value of the hostname line in $FAKE_SSH_G_CONFIG,
// or "" for none.
func configHostname() string {
	for _, line := range strings.Split(os.Getenv("FAKE_SSH_G_CONFIG"), "\n") {
		if f := strings.Fields(line); len(f) == 2 && strings.EqualFold(f[0], "hostname") {
			return f[1]
		}
	}
	return ""
}

// runPlain is a plain `ssh -N host` with the -L and -R forwards given. It
// waits while $FAKE_SSH_LINK_HOLD exists, then reports the connection and
// sets the forwards up. It names the host it reports authenticating to as
// ssh does, by the hostname in $FAKE_SSH_G_CONFIG when that has one, and
// $FAKE_SSH_AUTH_JUMP=<name> has it first report authenticating to <name>,
// as through a ProxyJump, before the hold. A forward that fails ends it
// with 255 when exitOnFail is set (ExitOnForwardFailure=yes). It logs its
// pid to $FAKE_SSH_PID_LOG and stays up until TERM or INT, until the file
// $FAKE_SSH_DROP_DIR/<pid> exists, or until its parent process ends (then
// it exits 255, so a crashed test leaves no ssh behind) unless
// $FAKE_SSH_OUTLIVE_PARENT is set. It polls for that
// file rather than relying on signals, which Windows lacks.
func runPlain(host string, lforwards, rforwards, dforwards []string, exitOnFail bool, parentGone func() bool) int {
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGTERM, os.Interrupt)
	for _, l := range lforwards {
		if _, _, ok := parseLocalForward(l); !ok {
			fmt.Fprintf(os.Stderr, "Bad local forwarding specification '%s'\n", l)
			return 255
		}
	}
	if jump := os.Getenv("FAKE_SSH_AUTH_JUMP"); jump != "" {
		fmt.Fprintf(os.Stderr, "Authenticated to %s ([127.0.0.1]:22) using \"publickey\".\n", jump)
	}
	for exists(os.Getenv("FAKE_SSH_LINK_HOLD")) {
		if parentGone() {
			return 255
		}
		select {
		case <-signals:
			fmt.Fprintln(os.Stderr, "Killed by signal 15.")
			return 255
		case <-time.After(50 * time.Millisecond):
		}
	}
	if name := configHostname(); name != "" {
		host = name
	}
	// What the process prints is held until it is up, so its pid is in the
	// log before a test sees a line that reports a link or forward ready.
	// A process that fails prints it all and is never logged.
	var out strings.Builder
	fmt.Fprintf(&out, "Authenticated to %s ([127.0.0.1]:22) using \"publickey\".\n", host)

	for _, l := range lforwards {
		bind, port, _ := parseLocalForward(l)
		// The forward-failure variables fail a plain -L as they fail an
		// `-O forward`, so a test can fail a forward on either transport.
		if msg := forwardFailure(l); msg != "" {
			fmt.Fprintln(&out, msg)
			if exitOnFail {
				fmt.Fprintln(&out, "Could not request local forwarding.")
				os.Stderr.WriteString(out.String())
				return 255
			}
			continue
		}
		ln, err := net.Listen("tcp", bind+":"+port)
		if err != nil {
			fmt.Fprintf(&out, "bind [%s]:%s: Address already in use\n", bind, port)
			if exitOnFail {
				fmt.Fprintln(&out, "Could not request local forwarding.")
				os.Stderr.WriteString(out.String())
				return 255
			}
			continue
		}
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				// $FAKE_SSH_FORWARD_GREETING is what the far end of each
				// forward says before it hangs up. Without it nothing
				// answers there, and the connection just ends.
				if greeting := os.Getenv("FAKE_SSH_FORWARD_GREETING"); greeting != "" {
					c.Write([]byte(greeting))
				}
				c.Close()
			}
		}()
		fmt.Fprintf(&out, "debug1: Local forwarding listening on %s port %s.\n", bind, port)
	}
	// A -D serves SOCKS5 as ssh's dynamic forward does (see serveSocks).
	for _, d := range dforwards {
		bind, port, ok := strings.Cut(d, ":")
		if !ok {
			bind, port = "127.0.0.1", d
		}
		ln, err := net.Listen("tcp", bind+":"+port)
		if err != nil {
			fmt.Fprintf(&out, "bind [%s]:%s: Address already in use\n", bind, port)
			if exitOnFail {
				fmt.Fprintln(&out, "Could not request local forwarding.")
				os.Stderr.WriteString(out.String())
				return 255
			}
			continue
		}
		go serveSocks(ln)
		fmt.Fprintf(&out, "debug1: Local forwarding listening on %s port %s.\n", bind, port)
	}
	for _, r := range rforwards {
		listen, connect, _ := strings.Cut(r, ":")
		// A forward from a port the server picks, 127.0.0.1:0, as one to a
		// Windows server is.
		dynamic := strings.HasPrefix(r, dynamicRForward)
		if dynamic {
			listen, connect = strings.TrimSuffix(dynamicRForward, ":"), strings.TrimPrefix(r, dynamicRForward)
		}
		// $FAKE_SSH_RFORWARD_SILENT makes the server never answer a -R:
		// neither success nor refusal is printed, and the process stays up.
		if os.Getenv("FAKE_SSH_RFORWARD_SILENT") != "" {
			continue
		}
		if os.Getenv("FAKE_SSH_RFORWARD_FAIL") != "" {
			if dynamic {
				fmt.Fprintln(&out, "Error: remote port forwarding failed for listen port 0")
			} else {
				fmt.Fprintf(&out, "Error: remote port forwarding failed for listen path %s\n", listen)
			}
			os.Stderr.WriteString(out.String())
			return 255
		}
		fmt.Fprintf(&out, "debug1: remote forward success for: listen %s, connect %s\n", listen, connect)
		if dynamic {
			fmt.Fprintf(&out, "Allocated port %s for remote forward to %s\n", allocatedPort(), connect)
		}
	}

	// The drop file is named for the pid, which the system hands out again
	// once a process has ended: a file left for an earlier process with
	// this pid is removed before the pid is logged, so a test can drop
	// only this process once it has seen it there, and the file that ends
	// this process is removed before it exits and frees the pid.
	pid := os.Getpid()
	drop := ""
	if dir := os.Getenv("FAKE_SSH_DROP_DIR"); dir != "" {
		drop = filepath.Join(dir, strconv.Itoa(pid))
		os.Remove(drop)
	}
	appendLine(os.Getenv("FAKE_SSH_PID_LOG"), fmt.Sprintf("%d %s", pid, strings.Join(os.Args[1:], " ")))
	os.Stderr.WriteString(out.String())
	for {
		select {
		case <-signals:
			fmt.Fprintln(os.Stderr, "Killed by signal 15.")
			return 255
		case <-time.After(50 * time.Millisecond):
		}
		if exists(drop) {
			os.Remove(drop)
			fmt.Fprintln(os.Stderr, "client_loop: send disconnect: Broken pipe")
			return 255
		}
		if parentGone() {
			return 255
		}
	}
}

// parseLocalForward splits a -L spec, 127.0.0.1:LOCAL:host:REMOTE or
// LOCAL:host:REMOTE, into its bind address and local port. ok is false for
// any other shape.
func parseLocalForward(spec string) (bind, port string, ok bool) {
	f := strings.Split(spec, ":")
	switch len(f) {
	case 4:
		bind, port = f[0], f[1]
	case 3:
		bind, port = "127.0.0.1", f[0]
	default:
		return "", "", false
	}
	if _, err := strconv.ParseUint(port, 10, 16); err != nil {
		return "", "", false
	}
	return bind, port, true
}

// forward answers `-O forward` with the local forward larg or the remote
// forward rarg, failing the ones the FAKE_SSH_*FORWARD* variables name.
func forward(sock, larg, rarg string) int {
	// A remote (-R) forward fails with $FAKE_SSH_RFORWARD_FAIL as the
	// message.
	if msg := os.Getenv("FAKE_SSH_RFORWARD_FAIL"); rarg != "" && msg != "" {
		fmt.Fprintln(os.Stderr, msg)
		return 255
	}
	if msg := fixedForwardFailure(larg); msg != "" {
		fmt.Fprintln(os.Stderr, msg)
		return 255
	}
	// A remote forward from a port the server picks: the mux client prints
	// the port on stdout. It waits first while the file named by
	// $FAKE_SSH_RFORWARD_HOLD exists.
	if strings.HasPrefix(rarg, dynamicRForward) {
		for exists(os.Getenv("FAKE_SSH_RFORWARD_HOLD")) {
			time.Sleep(50 * time.Millisecond)
		}
		fmt.Println(allocatedPort())
		return 0
	}
	// If the file named by $FAKE_SSH_FORWARD_KILLS_MASTER exists, the master
	// dies under this request: remove the file (so it happens once) and the
	// socket (the master exits when it is gone), and fail.
	if f := os.Getenv("FAKE_SSH_FORWARD_KILLS_MASTER"); f != "" && exists(f) {
		os.Remove(f)
		os.Remove(sock)
		fmt.Fprintln(os.Stderr, "mux_client_forward: read from master failed: Broken pipe")
		return 255
	}
	if msg := fileForwardFailure(larg); msg != "" {
		fmt.Fprintln(os.Stderr, msg)
		return 255
	}
	return 0
}

// dynamicForward answers `-O forward -D bind:port`: it fails as a master
// does when the port is taken, and otherwise starts a child that serves
// SOCKS5 there for as long as the master's socket exists, as the master
// would. The child writes to nothing of this process, which exits at once.
// $FAKE_SSH_DFORWARD_FAIL_FILE names a file: while it exists, every -D
// fails as for a taken port, once for each line it holds, the file going
// when the last is used.
func dynamicForward(sock, spec string) int {
	if f := os.Getenv("FAKE_SSH_DFORWARD_FAIL_FILE"); f != "" && exists(f) {
		b, _ := os.ReadFile(f)
		lines := strings.SplitN(strings.TrimRight(string(b), "\n"), "\n", 2)
		if len(lines) < 2 {
			os.Remove(f)
		} else {
			os.WriteFile(f, []byte(lines[1]+"\n"), 0o644)
		}
		fmt.Fprintln(os.Stderr, "mux_client_forward: forwarding request failed: Port forwarding failed")
		return 255
	}
	bind, port, ok := strings.Cut(spec, ":")
	if !ok {
		bind, port = "127.0.0.1", spec
	}
	ln, err := net.Listen("tcp", bind+":"+port)
	if err != nil {
		fmt.Fprintln(os.Stderr, "mux_client_forward: forwarding request failed: Port forwarding failed")
		return 255
	}
	// The child is handed the listener, so the port listens before this
	// returns, as the master's does.
	lf, err := ln.(*net.TCPListener).File()
	if err != nil {
		fmt.Fprintf(os.Stderr, "fake ssh: %v\n", err)
		return 255
	}
	exe, err := os.Executable()
	if err != nil {
		fmt.Fprintf(os.Stderr, "fake ssh: %v\n", err)
		return 255
	}
	cmd := exec.Command(exe, socksArg, sock)
	cmd.ExtraFiles = []*os.File{lf}
	if err := cmd.Start(); err != nil {
		fmt.Fprintf(os.Stderr, "fake ssh: %v\n", err)
		return 255
	}
	cmd.Process.Release()
	return 0
}

// socksArg is the first argument of the fake run as a master's dynamic
// forward.
const socksArg = "--fake-ssh-socks"

// serveSocksFor serves SOCKS5 on the listener it was handed, as its file
// 3, while the master socket sock exists.
func serveSocksFor(sock string) int {
	ln, err := net.FileListener(os.NewFile(3, "socks"))
	if err != nil {
		return 255
	}
	go serveSocks(ln)
	for exists(sock) {
		time.Sleep(50 * time.Millisecond)
	}
	return 0
}

// serveSocks answers SOCKS5 connect requests on ln as ssh's dynamic
// forward does: it says the request succeeded at once, then connects to
// the target, from this machine, and closes the client's connection when
// that fails.
func serveSocks(ln net.Listener) {
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		go func() {
			defer c.Close()
			target, err := socksRequest(c)
			if err != nil {
				return
			}
			if _, err := c.Write([]byte{5, 0, 0, 1, 0, 0, 0, 0, 0, 0}); err != nil {
				return
			}
			up, err := net.DialTimeout("tcp", target, 5*time.Second)
			if err != nil {
				return
			}
			defer up.Close()
			go func() {
				io.Copy(up, c)
				if tc, ok := up.(*net.TCPConn); ok {
					tc.CloseWrite()
				}
			}()
			io.Copy(c, up)
		}()
	}
}

// socksRequest reads a SOCKS5 greeting and connect request from c and
// returns the target it names.
func socksRequest(c net.Conn) (string, error) {
	head := make([]byte, 2)
	if _, err := io.ReadFull(c, head); err != nil {
		return "", err
	}
	if _, err := io.ReadFull(c, make([]byte, head[1])); err != nil {
		return "", err
	}
	if _, err := c.Write([]byte{5, 0}); err != nil {
		return "", err
	}
	req := make([]byte, 4)
	if _, err := io.ReadFull(c, req); err != nil {
		return "", err
	}
	var host string
	switch req[3] {
	case 1, 4:
		ip := make([]byte, 4)
		if req[3] == 4 {
			ip = make([]byte, 16)
		}
		if _, err := io.ReadFull(c, ip); err != nil {
			return "", err
		}
		host = net.IP(ip).String()
	case 3:
		n := make([]byte, 1)
		if _, err := io.ReadFull(c, n); err != nil {
			return "", err
		}
		name := make([]byte, n[0])
		if _, err := io.ReadFull(c, name); err != nil {
			return "", err
		}
		host = string(name)
	default:
		return "", fmt.Errorf("address type %d", req[3])
	}
	port := make([]byte, 2)
	if _, err := io.ReadFull(c, port); err != nil {
		return "", err
	}
	return net.JoinHostPort(host, strconv.Itoa(int(binary.BigEndian.Uint16(port)))), nil
}

// dynamicRForward starts a -R from a loopback port the server picks.
const dynamicRForward = "127.0.0.1:0:"

// allocatedPort is the port the server picks for a dynamicRForward:
// $FAKE_SSH_RFORWARD_PORT, or 50885.
func allocatedPort() string {
	if p := os.Getenv("FAKE_SSH_RFORWARD_PORT"); p != "" {
		return p
	}
	return "50885"
}

// forwardFailure returns the error that fails the local forward spec, or ""
// for one that goes through. A plain -L fails as an `-O forward` does.
func forwardFailure(spec string) string {
	if msg := fixedForwardFailure(spec); msg != "" {
		return msg
	}
	return fileForwardFailure(spec)
}

// fixedForwardFailure fails the forward from the local port
// $FAKE_SSH_FORWARD_FAIL, and every forward to the remote port
// $FAKE_SSH_FORWARD_FAIL_REMOTE.
func fixedForwardFailure(spec string) string {
	if port := os.Getenv("FAKE_SSH_FORWARD_FAIL"); port != "" && strings.HasPrefix(spec, "127.0.0.1:"+port+":") {
		return fmt.Sprintf("bind [127.0.0.1]:%s: Address already in use", port)
	}
	if port := os.Getenv("FAKE_SSH_FORWARD_FAIL_REMOTE"); port != "" && spec != "" && strings.HasSuffix(spec, ":localhost:"+port) {
		return fmt.Sprintf("channel_setup_fwd_listener_tcpip: cannot listen to port: %s", port)
	}
	return ""
}

// fileForwardFailure fails, while the file named by
// $FAKE_SSH_FORWARD_FAIL_FILE exists, the forward from the local port that
// is its content.
func fileForwardFailure(spec string) string {
	if f := os.Getenv("FAKE_SSH_FORWARD_FAIL_FILE"); f != "" && exists(f) {
		b, _ := os.ReadFile(f)
		port := strings.TrimRight(string(b), "\n")
		if strings.HasPrefix(spec, "127.0.0.1:"+port+":") {
			return fmt.Sprintf("bind [127.0.0.1]:%s: Address already in use", port)
		}
	}
	return ""
}

// appendLine appends line and a newline to the file at path. An empty path
// or a file that cannot be written is ignored.
func appendLine(path, line string) {
	if path == "" {
		return
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	f.WriteString(line + "\n")
}

// exists reports whether path names a file. An empty path names none.
func exists(path string) bool {
	if path == "" {
		return false
	}
	_, err := os.Stat(path)
	return err == nil
}

// touch creates the file at path, or empties it, as the shell's `: > path`
// does.
func touch(path string) {
	if f, err := os.Create(path); err == nil {
		f.Close()
	}
}

// sftpRead is the type of an SFTP request to read from an open file.
const sftpRead = 5

// serveUntilRead runs the SFTP server argv as a child and passes the client's
// requests on to it, packet by packet, up to the first read of a file. That
// read and everything after it are held: it writes this process's pid to the
// file hold and answers nothing more, as a server that stopped answering in
// the middle of a read would, until it is killed or its parent ends. The
// server's answers go straight to this process's output.
func serveUntilRead(argv []string, hold string, parentGone func() bool) int {
	server := exec.Command(argv[0], argv[1:]...)
	server.Stdout, server.Stderr = os.Stdout, os.Stderr
	requests, err := server.StdinPipe()
	if err != nil {
		fmt.Fprintf(os.Stderr, "fake ssh: %v\n", err)
		return 255
	}
	if err := server.Start(); err != nil {
		fmt.Fprintf(os.Stderr, "fake ssh: %s: %v\n", argv[0], err)
		return 255
	}
	go func() {
		for {
			// A packet is its length (four bytes, big-endian), then that
			// many bytes, the first of which is its type.
			var size [4]byte
			if _, err := io.ReadFull(os.Stdin, size[:]); err != nil {
				requests.Close()
				return
			}
			body := make([]byte, binary.BigEndian.Uint32(size[:]))
			if _, err := io.ReadFull(os.Stdin, body); err != nil {
				requests.Close()
				return
			}
			if len(body) > 0 && body[0] == sftpRead {
				os.WriteFile(hold, []byte(strconv.Itoa(os.Getpid())), 0o644)
				return
			}
			requests.Write(size[:])
			requests.Write(body)
		}
	}()
	for !parentGone() {
		time.Sleep(100 * time.Millisecond)
	}
	return 255
}

// holdStderrArg is the first argument of the fake run as a stderr holder.
const holdStderrArg = "--fake-ssh-hold-stderr"

// startStderrHolder starts this program again as a child that holds this
// process's stderr, and nothing else, until the file hold is gone. It is
// started before anything that would tie the child's life to this one's,
// so killing this process leaves it running.
func startStderrHolder(hold string) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	cmd := exec.Command(exe, holdStderrArg, hold)
	cmd.Stderr = os.Stderr
	return cmd.Start()
}

// holdStderr waits while the file hold exists, for two minutes at most so
// that a test that fails to remove it leaves nothing behind for long.
func holdStderr(hold string) int {
	deadline := time.Now().Add(2 * time.Minute)
	for exists(hold) && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	return 0
}

// floodStderr writes n (a decimal string, "" for none) lines to stderr: of
// the text line when it is not empty, else of a refused channel.
func floodStderr(line, n string) {
	count, _ := strconv.Atoi(n)
	for i := 1; i <= count; i++ {
		if line != "" {
			fmt.Fprintln(os.Stderr, line)
		} else {
			fmt.Fprintf(os.Stderr, "channel %d: open failed: connect failed: Connection refused\n", i)
		}
	}
}
