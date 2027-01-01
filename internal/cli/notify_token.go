package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"time"

	"github.com/spf13/cobra"

	"github.com/nearhost/nearhost/internal/config"
	"github.com/nearhost/nearhost/internal/control"
	"github.com/nearhost/nearhost/internal/engine"
	"github.com/nearhost/nearhost/internal/notify"
	"github.com/nearhost/nearhost/internal/report"
)

// notifyTokens is what `nearhost notify token` asks of the running core, or
// with none running, of the file of tokens.
type notifyTokens interface {
	NotifyTokens(ctx context.Context) ([]control.NotifyToken, error)
	AddNotifyToken(ctx context.Context, name string) (string, error)
	RemoveNotifyToken(ctx context.Context, name string) error
}

// openNotifyTokens is the running core, or the file of tokens when no core
// runs. A core that runs but doesn't answer is an error: nothing else may
// write the file while it does (see notify.Tokens).
func openNotifyTokens(ctx context.Context) (notifyTokens, error) {
	runDir, err := config.RunDir()
	if err != nil {
		return nil, err
	}
	var client *control.Client
	dialled := make(chan struct{})
	// The dial takes no context. One still under way when ctx ends is left
	// behind: the command ends without it.
	go func() {
		client, err = control.Dial(runDir)
		close(dialled)
	}()
	select {
	case <-ctx.Done():
		return nil, coreSilent(ctx.Err())
	case <-dialled:
	}
	switch {
	case err == nil:
		return client, nil
	case errors.Is(err, control.ErrNotRunning):
		// A core that is starting or stuck has no control socket that answers,
		// but holds the lock. One that can't be checked may be held.
		held, lockErr := engine.InstanceRunning(runDir)
		if held || lockErr != nil {
			return nil, coreSilent(cmp.Or(lockErr, err))
		}
	default:
		// What the core said, or a socket this user may not open.
		if _, ok := report.As(err); ok || errors.Is(err, fs.ErrPermission) {
			return nil, err
		}
		return nil, coreSilent(err)
	}
	path, err := config.NotifyTokensPath()
	if err != nil {
		return nil, err
	}
	return fileTokens{notify.OpenTokens(path, time.Now)}, nil
}

// coreSilent is the error when a core runs and can't be reached, so the file
// of tokens is not touched.
func coreSilent(err error) *report.Message {
	return report.Errorf(report.CoreLost, "Nearhost is running but didn't answer, so the tokens were left as they are.").
		Step("Stop it:", "nearhost stop").
		Then("Then run this again.").Wrap(err)
}

// fileTokens is the file of tokens, used with no core running.
type fileTokens struct{ tokens *notify.Tokens }

func (f fileTokens) NotifyTokens(context.Context) ([]control.NotifyToken, error) {
	list, err := f.tokens.List()
	out := make([]control.NotifyToken, len(list))
	for i, t := range list {
		out[i] = control.NotifyToken(t)
	}
	return out, err
}

func (f fileTokens) AddNotifyToken(_ context.Context, name string) (string, error) {
	return f.tokens.Add(name)
}

func (f fileTokens) RemoveNotifyToken(_ context.Context, name string) error {
	return removeToken(f.tokens, name)
}

// withNotifyTokens runs do on the tokens, all within notifySendLimit.
func withNotifyTokens(cmd *cobra.Command, do func(context.Context, notifyTokens) error) error {
	ctx, cancel := context.WithTimeout(orBackground(cmd.Context()), notifySendLimit)
	defer cancel()
	tokens, err := openNotifyTokens(ctx)
	if err != nil {
		return err
	}
	err = do(ctx, tokens)
	// The call was made and no answer came, so the core may have done it.
	var unanswered *url.Error
	if errors.As(err, &unanswered) || errors.Is(err, context.DeadlineExceeded) {
		return report.Errorf(report.CoreLost, "Nearhost is running but didn't answer in time.").
			Step("See what became of the tokens:", "nearhost notify token list").
			Step("If it stays stuck, stop it:", "nearhost stop").Wrap(err)
	}
	return notRunningOr(err)
}

func newNotifyTokenCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "token",
		Short: "Manage the tokens that send notifications over HTTPS",
		Long: "Manage the tokens that let a script or an app elsewhere on your network send\n" +
			"notifications to this machine's Nearhost over HTTPS. A token can do nothing\n" +
			"else.",
		Args: cobra.NoArgs,
		// Help and success would tell a script whose title is "token" that it
		// was sent.
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) > 0 {
				return groupRun(cmd, args)
			}
			return report.Errorf(report.CLIUsage, "nearhost notify token needs add, list or remove.").
				Step("Make a token:", "nearhost notify token add <name>").
				Step("List the tokens:", "nearhost notify token list").
				Step("End one:", "nearhost notify token remove <name>")
		},
	}
	cmd.AddCommand(&cobra.Command{
		Use:   "add <name>",
		Short: "Make a token and print it once",
		Long: "Make a token and print it, alone, on standard output, so that\n" +
			"TOKEN=$(nearhost notify token add ci) holds it. It isn't shown again. The\n" +
			"name, up to 32 letters, digits, dots, underscores or hyphens, is shown with\n" +
			"the notifications it sends.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return withNotifyTokens(cmd, func(ctx context.Context, tokens notifyTokens) error {
				token, err := tokens.AddNotifyToken(ctx, args[0])
				if err != nil {
					return err
				}
				if _, err := fmt.Fprintln(cmd.OutOrStdout(), token); err != nil {
					return err
				}
				report.To(cmd.Context(), report.Notef(report.NotifyTokenMade, "Keep this token now: it isn't shown again.").
					Because("It can send notifications and nothing else."))
				return nil
			})
		},
	}, &cobra.Command{
		Use:   "list",
		Short: "List the tokens",
		Long:  "List each token's name, when it was made and when it was last used.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return withNotifyTokens(cmd, func(ctx context.Context, tokens notifyTokens) error {
				list, err := tokens.NotifyTokens(ctx)
				if err != nil {
					return err
				}
				out := cmd.OutOrStdout()
				if len(list) == 0 {
					_, err := fmt.Fprintln(out, "There are no tokens. Make one with `nearhost notify token add <name>`.")
					return err
				}
				rows := [][]string{{"NAME", "CREATED", "LAST USED"}}
				for _, t := range list {
					rows = append(rows, []string{printable(t.Name), deviceAgo(t.Created), deviceAgo(t.LastUsed)})
				}
				return writeTable(out, rows)
			})
		},
	}, &cobra.Command{
		Use:   "remove <name>",
		Short: "End a token",
		Long:  "End the token with this name. It is refused from then on.",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return withNotifyTokens(cmd, func(ctx context.Context, tokens notifyTokens) error {
				err := tokens.RemoveNotifyToken(ctx, args[0])
				if m, ok := report.As(err); ok && m.Code == report.NotifyTokenUnknown {
					return m.Step("List the tokens:", "nearhost notify token list")
				}
				if err != nil {
					return err
				}
				_, err = fmt.Fprintf(cmd.OutOrStdout(), "Removed %q.\n", printable(args[0]))
				return err
			})
		},
	})
	return cmd
}
