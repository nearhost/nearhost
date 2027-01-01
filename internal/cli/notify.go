package cli

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/nearhost/nearhost/internal/agentapi"
	"github.com/nearhost/nearhost/internal/config"
	"github.com/nearhost/nearhost/internal/hostname"
	"github.com/nearhost/nearhost/internal/link"
	"github.com/nearhost/nearhost/internal/notify"
	"github.com/nearhost/nearhost/internal/report"
	"github.com/nearhost/nearhost/internal/transport"
)

// The longest `nearhost notify` waits, as cron jobs and shutdown scripts run
// it. Tests shorten them.
var (
	// notifyHelloLimit is for a Nearhost to say what it is. All are asked at
	// once, so a dead forward holds up no other.
	notifyHelloLimit = 2 * time.Second
	// notifySendLimit is for one Nearhost to answer a send, which it does
	// within 10 seconds, or a call about the tokens.
	notifySendLimit = 12 * time.Second
	// notifyInputLimit is for a piped body that was not asked for with -: a
	// pipe that stays open must not hold an alert back.
	notifyInputLimit = 5 * time.Second
)

// notifyToTerminal reports whether out is a terminal. Tests replace it.
var notifyToTerminal = func(out io.Writer) bool {
	f, ok := out.(*os.File)
	return ok && term.IsTerminal(int(f.Fd()))
}

// notifyDataWithin is how long standard input that is a pipe has to give
// something or close, before there is taken to be no body: cron and systemd
// can leave one open that never gives anything. Tests change it.
var notifyDataWithin = 200 * time.Millisecond

// notifyLastLook is how long, once that is up, data that has arrived has to
// be read: the reader may not have got to it yet. Tests change it.
var notifyLastLook = 20 * time.Millisecond

type notifyFlags struct {
	in          notify.Input
	priority    string
	requirePush bool
	json        bool
}

func newNotifyCmd() *cobra.Command {
	var f notifyFlags
	cmd := &cobra.Command{
		Use:   "notify <title> [body]",
		Short: "Send a notification to your devices",
		Long: `Send a notification to your paired devices and to Nearhost's list of
notifications. A title over 200 characters or a body over 4,000 is cut.

The body is the second argument, or else what is piped or redirected in.
Piped input that hasn't started at once is left out, and input that has is
read for up to 5 seconds. With - as the body it waits for a command that takes
time, and for all it writes. In a loop that reads its own standard input, add
</dev/null to the command, so that it leaves the loop's lines alone.

  nearhost notify "Build done"
  nearhost notify "Backup failed" "Exit status 1" --priority high --app backup
  log=$(make 2>&1) || printf '%s\n' "$log" | tail -n 20 |
    nearhost notify "Build failed" - --link https://example.com/builds

It sends to a Nearhost on this machine, its own or one connected to it over
SSH, taking one that can push first, its own among those, and tries the next
when one can't push. When this machine's own doesn't answer, it sends to the one
that is linked with it too, after the others. NEARHOST_SOCKET names the only one
to use.

It exits 0 once a Nearhost has listed the notification, with a warning when
nothing was pushed, unless its priority is low, and 1 when none took it. With
--require-push it also exits 1 when nothing was pushed, for a script with
another way to raise the alarm.`,
		Args: cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error { return runNotifySend(cmd, f, args) },
	}
	flags := cmd.Flags()
	flags.StringVar(&f.priority, "priority", string(notify.Normal), "low, normal or high; low is listed without a push, unless it is the first with its --key since one that was pushed")
	flags.StringVar(&f.in.App, "app", "", "the app or script it is about")
	flags.StringVar(&f.in.Key, "key", "", "a newer notification with the same key replaces the older one")
	flags.StringVar(&f.in.Link, "link", "", "an http or https address to open from it")
	flags.StringVar(&f.in.ID, "id", "", "send this ID only once, however often it is run")
	flags.BoolVar(&f.requirePush, "require-push", false, "exit 1 when nothing was pushed")
	flags.BoolVar(&f.json, "json", false, "print the result as JSON")
	cmd.AddCommand(newNotifyTokenCmd())
	return cmd
}

// runNotifySend sends the notification args and f describe, and says what
// became of it.
func runNotifySend(cmd *cobra.Command, f notifyFlags, args []string) error {
	f.in.Title, f.in.Priority = args[0], notify.Priority(f.priority)
	if f.requirePush && f.in.Priority == notify.Low {
		return report.Errorf(report.CLIUsage, "--require-push can't go with --priority low, which is not always pushed.")
	}
	if len(args) == 2 && args[1] != "-" {
		f.in.Body = args[1]
	} else {
		f.in.Body = notifyBody(cmd.InOrStdin(), len(args) == 2)
	}
	// The core's own rules, applied here so that a long body is cut to fit a
	// request, and so that the ID is made once for every Nearhost tried.
	in, err := notify.Clean(f.in)
	if err != nil {
		return err
	}
	ctx := orBackground(cmd.Context())
	paths, err := notifyPaths()
	if err != nil {
		return err
	}
	cores, heard, none := notifyCores(ctx, paths)
	to, result, err := sendNotification(ctx, cores, none, !mayUseLink(heard), in)
	if err != nil {
		return err
	}
	if err := printNotified(cmd.OutOrStdout(), f.json, to, result); err != nil {
		return err
	}
	if result.Delivered > 0 {
		return nil
	}
	switch {
	case f.requirePush:
		return notPushed(report.Errorf, report.NotifyPushRequired, to, result.Reason)
	case in.Priority != notify.Low && result.Reason != notify.ReasonLow:
		// A low one is listed for the record. A routine "OK" from cron would
		// otherwise send a mail each time while no device takes pushes.
		report.To(cmd.Context(), notPushed(report.Warnf, report.NotifyNotPushed, to, result.Reason))
	}
	return nil
}

// notifyBody is the body in standard input, or "". Only as much is read as a
// request may hold, which is far over what a body may. With asked, for -, all
// of it is waited for. Without, a terminal or another device is not read, and
// a pipe is left once it has given nothing for notifyDataWithin, or has not
// ended within notifyInputLimit.
func notifyBody(in io.Reader, asked bool) string {
	bounded := !asked
	if file, ok := in.(*os.File); ok && bounded {
		info, err := file.Stat()
		if err != nil || info.Mode()&os.ModeCharDevice != 0 {
			return ""
		}
		bounded = !info.Mode().IsRegular()
	}
	in = io.LimitReader(in, notify.MaxRequest)
	// What was read before an error is sent: a cut alert beats a lost one.
	var body []byte
	if bounded {
		body = readWhileOpen(in)
	} else {
		body, _ = io.ReadAll(in)
	}
	return strings.TrimRight(string(wholeRunes(body)), "\r\n")
}

// readWhileOpen is what in, a pipe that may never end, gives within the
// limits of notifyBody.
func readWhileOpen(in io.Reader) []byte {
	chunks, done := make(chan []byte), make(chan struct{})
	defer close(done)
	// A read under way when time is up is left behind: the command ends
	// without it.
	go func() {
		defer close(chunks)
		buf := make([]byte, 4096)
		for {
			n, err := in.Read(buf)
			if n > 0 {
				select {
				case chunks <- bytes.Clone(buf[:n]):
				case <-done:
					return
				}
			}
			if err != nil {
				return
			}
		}
	}()
	var body []byte
	first, end := time.After(notifyDataWithin), time.After(notifyInputLimit)
	for {
		select {
		case chunk, more := <-chunks:
			if !more {
				return body
			}
			body, first = append(body, chunk...), nil
		case <-first:
			select {
			case chunk, more := <-chunks:
				if !more {
					return body
				}
				body, first = append(body, chunk...), nil
			case <-time.After(notifyLastLook):
				return nil
			}
		case <-end:
			return body
		}
	}
}

// wholeRunes is b without the start of a character at its end, which is left
// where reading stopped in the middle of one.
func wholeRunes(b []byte) []byte {
	for i := len(b) - 1; i >= 0 && i >= len(b)-utf8.UTFMax; i-- {
		if utf8.RuneStart(b[i]) {
			if !utf8.FullRune(b[i:]) {
				return b[:i]
			}
			break
		}
	}
	return b
}

// notifyHello is what a Nearhost says of itself that matters here.
type notifyHello struct {
	Origin       string   `json:"origin"`
	Machine      string   `json:"machine"`
	Laptop       string   `json:"laptop"`
	Capabilities []string `json:"capabilities"`
	Push         bool     `json:"push"`
}

// notifyCore is a Nearhost this machine can reach.
type notifyCore struct {
	// path is its socket, or the file naming its port.
	path  string
	base  string
	token string
	http  *http.Client
	hello notifyHello
}

// name is what the Nearhost is called in messages.
func (c *notifyCore) name() string {
	return printable(cmp.Or(c.hello.Machine, c.hello.Laptop, filepath.Base(c.path)))
}

// own reports whether it is this machine's own: a forwarded one is told it is
// reached from a server's name.
func (c *notifyCore) own() bool { return c.hello.Origin == config.LocalServer }

// loopbackAddr is the only kind of address a token is sent to.
var loopbackAddr = regexp.MustCompile(`^127\.0\.0\.1:[0-9]{1,5}$`)

// openNotifyCore is the Nearhost at path, a socket or an .addr file, with the
// token beside it, or false when the file names nothing to call. It is called
// as the skill's script calls it.
func openNotifyCore(path string) (*notifyCore, bool) {
	c := &notifyCore{path: path, base: "http://nearhost"}
	network, address := "unix", path
	tokenFile, isAddr := strings.CutSuffix(path, ".addr")
	if isAddr {
		line, _, _ := strings.Cut(readStart(path), "\n")
		line = strings.TrimRight(line, "\r")
		if !loopbackAddr.MatchString(line) {
			return nil, false
		}
		network, address, c.base = "tcp", line, "http://"+line
	} else {
		tokenFile = strings.TrimSuffix(path, ".sock")
	}
	// The file holds the header line that carries the token.
	for line := range strings.Lines(readStart(tokenFile + ".token")) {
		if name, value, ok := strings.Cut(line, ":"); ok && strings.EqualFold(name, agentapi.TokenHeader) {
			c.token = strings.TrimSpace(value)
		}
	}
	var d net.Dialer
	c.http = &http.Client{
		// No proxy, and no redirect: either would be given the token.
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return d.DialContext(ctx, network, address)
			},
			DisableKeepAlives: true,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return c, true
}

// readStart is the start of the file at path, or "" when it can't be read.
func readStart(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	b, _ := io.ReadAll(io.LimitReader(f, 4096))
	return string(b)
}

// call makes one request within limit and returns the answer's status,
// headers and body.
func (c *notifyCore) call(ctx context.Context, limit time.Duration, method, path string, data []byte) (int, http.Header, []byte, error) {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, bytes.NewReader(data))
	if err != nil {
		return 0, nil, nil, err
	}
	if c.token != "" {
		req.Header.Set(agentapi.TokenHeader, c.token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, nil, nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, notify.MaxRequest))
	return resp.StatusCode, resp.Header, body, err
}

// problemIn is the message in an answer's body, or nil.
func problemIn(body []byte) *report.Message {
	var m report.Message
	if json.Unmarshal(body, &m) != nil || m.Title == "" {
		return nil
	}
	return &m
}

// socketsDirError is the error to report when reading dir, ~/.nearhost, failed
// with err, or nil when nothing is there, which means no cores. Windows says
// that a file read as a directory does not exist, so dir itself is looked at.
func socketsDirError(err error, dir string) error {
	if errors.Is(err, fs.ErrNotExist) {
		info, lookErr := os.Lstat(dir)
		switch {
		case errors.Is(lookErr, fs.ErrNotExist):
			return nil
		case lookErr != nil:
			return lookErr
		case info.IsDir():
			return nil // made since it was read
		}
		// A file, or a link to nothing.
	}
	return report.Errorf(report.NotifySocketsUnreadable, "Nearhost can't read %s.", printable(dir)).
		Then("Check that it is a folder you may read, then send it again.").Wrap(err)
}

// notifyPaths are the sockets and address files to try: the one
// NEARHOST_SOCKET names, or every one in ~/.nearhost.
func notifyPaths() ([]string, error) {
	if path := os.Getenv("NEARHOST_SOCKET"); path != "" {
		return []string{path}, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(home, transport.AgentDir)
	// With no directory there is no Nearhost, which the caller says.
	entries, err := os.ReadDir(dir)
	if err != nil {
		if err := socketsDirError(err, dir); err != nil {
			return nil, err
		}
	}
	var paths []string
	for _, e := range entries {
		if ext := filepath.Ext(e.Name()); ext == ".sock" || ext == ".addr" {
			paths = append(paths, filepath.Join(dir, e.Name()))
		}
	}
	return paths, nil
}

// notifyCores is the Nearhosts that answer and take notifications, the one to
// try first at the front: those that can push before the rest, and this
// machine's own first among each. With none, none is the error to report. heard
// is every one at paths that gave any answer, a refusal too.
func notifyCores(ctx context.Context, paths []string) (cores, heard []*notifyCore, none error) {
	answered := make([]*notifyCore, len(paths))
	anything := make([]*notifyCore, len(paths))
	refused := make([]*report.Message, len(paths))
	var wg sync.WaitGroup
	for i, path := range paths {
		c, ok := openNotifyCore(path)
		if !ok {
			continue
		}
		wg.Go(func() {
			status, _, body, err := c.call(ctx, notifyHelloLimit, http.MethodGet, "/v1", nil)
			if status != 0 {
				anything[i] = c
			}
			switch {
			case err != nil:
			case status == http.StatusUnauthorized:
				refused[i] = problemIn(body)
			case status == http.StatusOK && json.Unmarshal(body, &c.hello) == nil:
				answered[i] = c
			}
		})
	}
	wg.Wait()
	heard = slices.DeleteFunc(anything, func(c *notifyCore) bool { return c == nil })

	var lacking []string
	for _, c := range answered {
		switch {
		case c == nil:
		case slices.Contains(c.hello.Capabilities, "notifications"):
			cores = append(cores, c)
		default:
			lacking = append(lacking, c.name())
		}
	}
	if len(cores) > 0 {
		slices.SortStableFunc(cores, func(a, b *notifyCore) int {
			return cmp.Or(falseFirst(!a.hello.Push, !b.hello.Push), falseFirst(!a.own(), !b.own()),
				cmp.Compare(a.name(), b.name()))
		})
		return cores, heard, nil
	}
	if len(lacking) > 0 {
		return nil, heard, report.Errorf(report.CoreAPIMismatch, "Nearhost on %s doesn't support notifications yet.", strings.Join(lacking, ", ")).
			Then("Update Nearhost there, then send it again.")
	}
	// A token that is refused is worth saying only when no other answers.
	for _, m := range refused {
		if m != nil {
			return nil, heard, m
		}
	}
	m := coreNotRunning(nil)
	if path := os.Getenv("NEARHOST_SOCKET"); path != "" {
		m.Because("Nothing answers on NEARHOST_SOCKET (%s). Unset it to look in ~/%s.", printable(path), transport.AgentDir)
	}
	return nil, heard, m
}

// mayUseLink reports whether a notification may go to the core that this
// machine's own is linked with, when heard are those that gave any answer: only
// when its own gave none.
func mayUseLink(heard []*notifyCore) bool {
	if slices.ContainsFunc(heard, (*notifyCore).own) {
		return false
	}
	if len(heard) == 0 {
		return true
	}
	// One that refused the call didn't say whose it is, but its socket does.
	// Without a link there is no need to know, nor to make the ID.
	if _, linked, err := linkedPeer(); err != nil || !linked {
		return true
	}
	id, err := config.InstallID()
	home, homeErr := os.UserHomeDir()
	if err != nil || homeErr != nil {
		return true
	}
	return !slices.ContainsFunc(heard, func(c *notifyCore) bool { return c.path == agentSocket(home, id) })
}

// linkedPeer is the core that this machine's own is linked with, as that one
// left it in link.json.
func linkedPeer() (p link.Peer, linked bool, err error) {
	path, err := config.LinkPath()
	if err != nil {
		return link.Peer{}, false, err
	}
	return link.OpenFile(path).Peer()
}

// sendThroughLink gives in to p, a linked core, as its own core would name this
// machine.
func sendThroughLink(ctx context.Context, p link.Peer, in notify.Input) (notify.Result, error) {
	c, err := link.NewClient(p)
	if err != nil {
		return notify.Result{}, err
	}
	host, _ := osHostname() // without a name p takes it for its own core's machine
	return c.Send(ctx, hostname.Short(host), in)
}

// falseFirst orders false before true.
func falseFirst(a, b bool) int {
	switch {
	case a == b:
		return 0
	case b:
		return -1
	}
	return 1
}

// sendNotification gives in to each of cores in turn until one delivers it,
// or has a reason that trying another would go against. Every one gets the
// same ID, so that a core that has it does not alert twice; one that did not
// answer may still send it, and a second alert beats none. It returns the
// best answer and who gave it: a core that listed it beats ones that didn't
// take it. With none it returns the error to report, which is none when there
// are no cores.
//
// Unless ownAnswers, or once this machine's own gives no answer to the send, the
// core linked with that one is tried last, if NEARHOST_SOCKET names no other.
func sendNotification(ctx context.Context, cores []*notifyCore, none error, ownAnswers bool, in notify.Input) (*notifyCore, notify.Result, error) {
	data, err := json.Marshal(in)
	if err != nil {
		return nil, notify.Result{}, err
	}
	var (
		listedBy *notifyCore
		listed   notify.Result
		failures []string
		cause    error
		limited  error // a core had too many, which the linked one may not have had
	)
	throughLink := func() bool { return !ownAnswers && os.Getenv("NEARHOST_SOCKET") == "" }
cores:
	for _, c := range cores {
		status, header, body, err := c.call(ctx, notifySendLimit, http.MethodPost, "/v1/notifications", data)
		var result notify.Result
		switch {
		case err != nil:
			cause = err
			ownAnswers = ownAnswers && !c.own()
			failures = append(failures, fmt.Sprintf("Nearhost on %s didn't answer; it may still send it.", c.name()))
		case status == http.StatusOK && json.Unmarshal(body, &result) == nil && result.ID != "":
			switch {
			case result.Delivered > 0, result.Reason == notify.ReasonLow,
				result.Reason == notify.ReasonMuted, result.Reason == notify.ReasonPending:
				return c, result, nil
			case listedBy == nil:
				listedBy, listed = c, result
			}
		default:
			problem := problemIn(body)
			// Another would be given the same mistake, or the same flood.
			if status == http.StatusBadRequest || status == http.StatusTooManyRequests {
				refused := refusal(c, status, header, problem)
				if status == http.StatusTooManyRequests && throughLink() {
					limited = refused
					break cores
				}
				if listedBy != nil {
					return listedBy, listed, nil
				}
				return nil, notify.Result{}, refused
			}
			said := fmt.Sprintf("it answered %d.", status)
			if problem != nil {
				said = printable(problem.Title)
			}
			failures = append(failures, fmt.Sprintf("Nearhost on %s: %s", c.name(), said))
		}
	}
	tried := len(cores) > 0
	if throughLink() {
		p, linked, err := linkedPeer()
		switch {
		case err != nil:
			failures = append(failures, report.From(err).Title)
		case linked:
			to := &notifyCore{hello: notifyHello{Machine: p.Machine}}
			result, err := sendThroughLink(ctx, p, in)
			switch m := report.From(err); {
			case err == nil && (listedBy == nil || result.Delivered > 0 || result.Reason == notify.ReasonPending):
				return to, result, nil
			case err == nil, listedBy != nil:
			case m.Code == report.NotifyInvalid, m.Code == report.NotifyLimited:
				return nil, notify.Result{}, m
			default:
				tried = true
				failures = append(failures, fmt.Sprintf("Nearhost on %s, which is linked with this machine's: %s", to.name(), printable(m.Title)))
			}
		}
	}
	if listedBy != nil {
		return listedBy, listed, nil
	}
	if limited != nil {
		return nil, notify.Result{}, limited
	}
	m := coreNotRunning(cause)
	if none != nil {
		m = report.From(none)
	}
	if tried && m.Code == report.CoreNotRunning {
		m.Title = "No Nearhost took the notification."
	}
	for _, f := range failures {
		m.Because("%s", f)
	}
	return nil, notify.Result{}, m
}

// refusal is the error of a core that refused the notification: its own
// message, or one with the status and how long to wait when it sent none.
func refusal(c *notifyCore, status int, header http.Header, problem *report.Message) *report.Message {
	if problem != nil {
		return problem
	}
	code := report.NotifyInvalid
	if status == http.StatusTooManyRequests {
		code = report.NotifyLimited
	}
	m := report.Errorf(code, "Nearhost on %s refused the notification (%d).", c.name(), status)
	if after := header.Get("Retry-After"); after != "" {
		m.Because("Try again in %s s.", printable(after))
	}
	return m
}

// notifySent is what --json prints: the result and the Nearhost that took it.
type notifySent struct {
	notify.Result
	Core string `json:"core"`
}

// printNotified writes to out what a Nearhost answered: with asJSON always,
// and otherwise for a terminal alone, as cron mails whatever is written. A
// warning or an error says what went wrong.
func printNotified(out io.Writer, asJSON bool, to *notifyCore, r notify.Result) error {
	if asJSON {
		b, err := json.Marshal(notifySent{r, to.name()})
		if err != nil {
			return err
		}
		_, err = out.Write(append(escapeUnprintable(b), '\n'))
		return err
	}
	if !notifyToTerminal(out) {
		return nil
	}
	var err error
	switch {
	case r.Duplicate:
		_, err = fmt.Fprintf(out, "Nearhost on %s already had ID %s, so nothing new was sent.\n", to.name(), printable(r.ID))
	case r.Delivered == 1:
		_, err = fmt.Fprintf(out, "Sent to 1 device by Nearhost on %s (ID %s).\n", to.name(), printable(r.ID))
	case r.Delivered > 1:
		_, err = fmt.Fprintf(out, "Sent to %d devices by Nearhost on %s (ID %s).\n", r.Delivered, to.name(), printable(r.ID))
	default:
		_, err = fmt.Fprintf(out, "Listed by Nearhost on %s (ID %s).\n", to.name(), printable(r.ID))
	}
	return err
}

// notPushed is the warning, or with --require-push the error, for a
// notification that to listed and pushed to no device for reason.
func notPushed(level func(report.Code, string, ...any) *report.Message, code report.Code, to *notifyCore, reason notify.Reason) *report.Message {
	say := func(why string) *report.Message {
		return level(code, "The notification is listed on %s, but %s.", to.name(), why)
	}
	switch reason {
	case notify.ReasonMuted:
		return say("every device has muted it").
			Then("To get these, unmute the sender in Nearhost's notification settings on the device.")
	case notify.ReasonPending:
		return say("not pushed yet").Because("Nearhost is still trying, for up to 10 minutes.")
	case notify.ReasonNoDevices:
		return say("no paired device takes notifications").
			Step("On "+to.name()+", pair a device:", "nearhost pair").
			Then("Then turn notifications on in Nearhost on the device.")
	case notify.ReasonNotNetworked:
		return say("networked mode is off there, so no device can be reached").
			Then("Turn it on with a network: section in the config on " + to.name() + ".")
	case notify.ReasonPushFailed:
		return say("the push failed").Step("Check the machine, on "+to.name()+":", "nearhost doctor")
	}
	return say("nothing was pushed (" + printable(string(reason)) + ")")
}
