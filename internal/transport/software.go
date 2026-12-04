package transport

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"os/exec"
	"regexp"
	"strings"
	"time"
)

// softwareTimeout bounds how long Software waits for a server to say what
// it runs.
const softwareTimeout = 10 * time.Second

// softwarePattern finds the software a server announces, in the line
// `ssh -v` prints as soon as the connection is made, before any
// authentication:
// "debug1: Remote protocol version 2.0, remote software version OpenSSH_9.6".
var softwarePattern = regexp.MustCompile(`remote software version (\S+)`)

// errProxied is Software's error for a host reached through a ProxyJump or
// ProxyCommand: the software ssh -v reports first is a jump host's, and
// which line is the server's cannot be told.
var errProxied = errors.New("the server is reached through another host")

// errNoSoftware is Software's error when ssh ended, or the time ran out,
// before the server said what it runs.
var errNoSoftware = errors.New("the server did not say what software it runs")

// Software is the SSH software the server announces, such as
// "OpenSSH_9.6" or "OpenSSH_for_Windows_9.5". It makes a connection of its
// own, as Check does, and ends it as soon as the server has said, before any
// authentication: it never prompts, nor waits for a key, an agent or a shell.
// A host reached through a ProxyJump or ProxyCommand gets errProxied, and no
// connection.
func (s *Session) Software(ctx context.Context) (string, error) {
	return software(ctx, &s.supervision, s.command, s.host)
}

// Software is the SSH software the server announces, as Session.Software
// reads it.
func (p *perProcess) Software(ctx context.Context) (string, error) {
	return software(ctx, &p.supervision, p.command, p.host)
}

// software runs ssh -v by command for host's software, as Software says.
func software(ctx context.Context, v *supervision, command func(context.Context, ...string) *exec.Cmd, host string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, softwareTimeout)
	defer cancel()
	// ssh -v passes -v on to a ProxyJump's ssh, whose jump host announces
	// its software first; a ProxyCommand may print anything.
	g := command(ctx, "-N", "-G", "--", host)
	g.WaitDelay = procWaitDelay
	var config bytes.Buffer
	g.Stdout = &config
	if err := v.runSSH(g); err != nil {
		return "", err
	}
	if proxied(config.String()) {
		return "", errProxied
	}
	cmd := command(ctx, append([]string{"-v"}, checkArgs(host)...)...)
	pipe, err := cmd.StderrPipe()
	if err != nil {
		return "", err
	}
	if err := v.startSSH(cmd); err != nil {
		return "", err
	}
	// The read runs on its own, as a ProxyCommand child may hold ssh's
	// stderr open after ssh ends. Ending ssh, then Wait, closes the pipe
	// and ends the read whatever holds it.
	found := make(chan string, 1)
	go func() {
		sc := bufio.NewScanner(pipe)
		for sc.Scan() {
			if m := softwarePattern.FindStringSubmatch(sc.Text()); m != nil {
				found <- m[1]
				return
			}
		}
		found <- ""
	}()
	defer func() {
		cancel()
		_ = cmd.Wait()
	}()
	select {
	case sw := <-found:
		if sw == "" {
			return "", errNoSoftware
		}
		return sw, nil
	case <-ctx.Done():
		return "", errNoSoftware
	}
}

// proxied says whether `ssh -G` output sets a ProxyJump or ProxyCommand.
func proxied(config string) bool {
	for _, key := range []string{"proxyjump", "proxycommand"} {
		if v := ConfigValue(config, key); v != "" && !strings.EqualFold(v, "none") {
			return true
		}
	}
	return false
}

// WindowsSoftware says what software announced by a server tells of its
// system: windows when it is the OpenSSH Microsoft ships with Windows, and
// known when the answer is sure either way. Any other OpenSSH is a server
// that is not Windows; or one, such as Cygwin's, whose shell runs uname as
// on Linux. Other software says nothing.
func WindowsSoftware(sw string) (windows, known bool) {
	switch {
	case strings.HasPrefix(sw, "OpenSSH_for_Windows"):
		return true, true
	case strings.HasPrefix(sw, "OpenSSH_"):
		return false, true
	}
	return false, false
}
