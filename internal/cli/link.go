package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os/signal"
	"time"

	"github.com/spf13/cobra"

	"github.com/nearhost/nearhost/internal/control"
	"github.com/nearhost/nearhost/internal/hostname"
	"github.com/nearhost/nearhost/internal/link"
	"github.com/nearhost/nearhost/internal/report"
)

// linkAPI is what `nearhost link` and `nearhost unlink` ask of the core.
type linkAPI interface {
	NewLinkCode(ctx context.Context) (control.LinkCode, error)
	LinkCodeState(ctx context.Context, code string) (control.LinkCodeState, error)
	JoinLink(ctx context.Context, url string) (control.LinkInfo, error)
	LinkInfo(ctx context.Context) (control.LinkInfo, error)
	Unlink(ctx context.Context) (told bool, err error)
	Devices(ctx context.Context) ([]control.DeviceInfo, error)
}

// dialLink dials the running core.
func dialLink() (linkAPI, error) {
	c, err := dialCore()
	if err != nil {
		return nil, err
	}
	return c, nil
}

func newLinkCmd(dial func() (linkAPI, error)) *cobra.Command {
	return &cobra.Command{
		Use:   "link [link]",
		Short: "Link this Nearhost with the one on another machine",
		Long: "Link the running Nearhost with one on another machine, so that either can send\n" +
			"notifications to the same devices. Both must be in networked mode.\n\n" +
			"Run it with nothing on the machine whose app your devices use. It prints a\n" +
			"link, then waits until the other machine has used it. The link works once and\n" +
			"expires after 10 minutes, when link exits 1.\n\n" +
			"Run it with that link, in quotes, on the other machine. Devices that got\n" +
			"notifications from that machine's own app then get them from the first one's.\n\n" +
			"A Nearhost links with one other. `nearhost unlink` ends the link.",
		Example: "  nearhost link\n  nearhost link 'https://nearhost.lab.example.dev/link#K7Q2MFXD'",
		Args:    cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := dial()
			if err != nil {
				return notRunningOr(err)
			}
			if len(args) > 0 {
				return notRunningOr(joinLink(cmd, c, args[0]))
			}
			return notRunningOr(waitLink(cmd, c))
		},
	}
}

// waitLink prints a link for the other machine and waits until it is used.
func waitLink(cmd *cobra.Command, c linkAPI) error {
	ctx, stop := signal.NotifyContext(orBackground(cmd.Context()), stopSignals()...)
	defer stop()
	code, err := c.NewLinkCode(ctx)
	if err != nil {
		return err
	}
	out := cmd.OutOrStdout()
	fmt.Fprintf(out, "On the other machine, run:\n  nearhost link '%s'\nWaiting for it. The link works once and expires in %s.\n", printable(code.URL), expiresIn(code.Expires))
	tick := time.NewTicker(pairPoll)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return report.Errorf(report.Interrupted, "Interrupted before the other machine used the link.").ExitCode(interruptedCode).Wrap(ctx.Err())
		case <-tick.C:
		}
		st, err := c.LinkCodeState(ctx, link.CodeIn(code.URL))
		if err != nil {
			if ctx.Err() != nil {
				continue
			}
			return err
		}
		switch {
		case st.Linked:
			_, err := fmt.Fprintf(out, "Linked with %s.\n", printable(st.Machine))
			return err
		case st.Failed:
			other := printable(st.Machine)
			return report.Errorf(report.LinkRefused, "Linking failed on %s, which ended the link again.", other).
				Because("What the command printed on %s says why.", other).
				Step("Once that is put right, get a new link:", "nearhost link")
		case st.Expired:
			// The core says when: a join that began in time may end later.
			return report.Errorf(report.LinkCodeInvalid, "The link expired before the other machine used it.").
				Step("Get a new one:", "nearhost link")
		}
	}
}

// joinLink links this machine with the one that gave url.
func joinLink(cmd *cobra.Command, c linkAPI, url string) error {
	ctx := orBackground(cmd.Context())
	// Joining ends the devices' subscriptions, so it is asked now whether
	// there are any. Not knowing is no reason not to link.
	devices, _ := c.Devices(ctx)
	info, err := c.JoinLink(ctx, url)
	if err != nil {
		return err
	}
	here := "this machine"
	if name, err := osHostname(); err == nil {
		here = cmp.Or(hostname.Short(name), here)
	}
	here, other := printable(here), printable(info.Machine)
	out := cmd.OutOrStdout()
	if _, err := fmt.Fprintf(out, "Linked with %s. Devices that get notifications from %s now get them from %s too.\n", other, other, here); err != nil {
		return err
	}
	for _, d := range devices {
		if d.Push != nil && d.Push.Subscribed {
			_, err := fmt.Fprintf(out, "Devices that got them from %s's own app were turned off, so that nothing comes twice.\n", here)
			return err
		}
	}
	return nil
}

func newUnlinkCmd(dial func() (linkAPI, error)) *cobra.Command {
	return &cobra.Command{
		Use:   "unlink",
		Short: "End the link with the Nearhost on another machine",
		Long: "End the link that `nearhost link` made, on both machines. This machine's\n" +
			"devices get notifications again once its app is next opened on them. When the\n" +
			"other machine can't be reached, run it there too.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := orBackground(cmd.Context())
			c, err := dial()
			if err != nil {
				return notRunningOr(err)
			}
			// Its name goes with the link. A link whose file can't be read
			// can be ended too.
			info, err := c.LinkInfo(ctx)
			if errors.Is(err, control.ErrNotRunning) {
				return coreNotRunning(err)
			}
			other := printable(cmp.Or(info.Machine, "the other machine"))
			told, err := c.Unlink(ctx)
			if err != nil {
				return notRunningOr(err)
			}
			if _, err := fmt.Fprintf(cmd.OutOrStdout(), "Unlinked from %s. This machine's devices get notifications again once its app is next opened on them.\n", other); err != nil {
				return err
			}
			if !told {
				report.To(cmd.Context(), report.Warnf(report.LinkUnreachable, "Nearhost couldn't end the link on %s, which may still have its half.", other).
					Step("End it there too, on "+other+":", "nearhost unlink"))
			}
			return nil
		},
	}
}
