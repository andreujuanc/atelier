package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/charmbracelet/x/term"
	"github.com/spf13/cobra"

	"github.com/andreujuanc/atelier/internal/app"
	"github.com/andreujuanc/atelier/internal/harness"
	"github.com/andreujuanc/atelier/internal/sandbox"
)

// loginLong is the help of atl harness login (and atl token) after its
// first paragraph.
const loginLong = "Claude Code: run `claude setup-token` in tmux: approve access in the browser (paste the code\n" +
	"back if it asks), then press Enter to come back. atl reads the token from that screen and\n" +
	"stores it in a file only atl reads (mode 0600, in no task container); if it cannot find it\n" +
	"there it asks you to paste it. Sandboxed sessions use the stored token while neither\n" +
	"CLAUDE_CODE_OAUTH_TOKEN nor ANTHROPIC_API_KEY is set where atl runs. The token lasts a\n" +
	"year: log in again then (atl doctor warns a month before).\n\n" +
	"--paste stores a Claude Code token you already have, read from the terminal without echo\n" +
	"(or from standard input).\n\n" +
	"Antigravity: run agy in a throwaway container of the task image, in tmux: choose Sign in\n" +
	"with Google (personal account) or Use a Google Cloud project (work account: then a Gemini\n" +
	"Enterprise licence or pay-as-you-go, the project ID and location), open the URL, paste the\n" +
	"code back, then /quit agy. atl keeps agy's OAuth token and default project in the\n" +
	"workspace's run dir (mode 0600, in no task container) and mounts the token read-only into\n" +
	"each task container: every task's agent can read it. With the sandbox off agy uses your\n" +
	"own login (~/.gemini): there is nothing to store.\n\n" +
	"With the sandbox on, the task image must have the harness first (atl harness add)."

// tokenCmd is atl token, the older name of atl harness login: the agent
// is --agent, else the workspace's default, else the one installed
// (app.TokenAgent).
func (c *cli) tokenCmd() *cobra.Command {
	var paste bool
	var agent string
	cmd := &cobra.Command{
		Use:   "token [--agent claude|antigravity] [--paste]",
		Short: "Log in an agent for sandboxed sessions (the same as atl harness login)",
		Long: "The same as atl harness login <name>. Which agent: --agent, else the workspace's default\n" +
			"agent (harness in atelier.toml, $ATL_HARNESS), else the one the task image (with the sandbox\n" +
			"off: PATH) has.\n\n" + loginLong,
		Args: args(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			ap, err := c.pathsApp() // the database is not needed
			if err != nil {
				return err
			}
			return c.login(cmd, ap, agent, paste)
		},
	}
	cmd.Flags().BoolVar(&paste, "paste", false, "store a Claude Code token you already have instead of running claude setup-token")
	cmd.Flags().StringVar(&agent, "agent", "", "the agent to log in: claude or antigravity (default: the workspace's default agent, else the one installed)")
	return cmd
}

// login logs in agent ("": app.TokenAgent picks) for sandboxed sessions.
// Claude Code: it runs `claude setup-token` in tmux for the user and
// stores the token it prints where only atl reads it (see
// app.SetupToken); with paste it stores a token the user already has.
// Antigravity: it runs agy in a throwaway container for the user to log
// in and keeps that login (see app.AgyLogin). Both check first that the
// task image has the harness (app's checkTokenImage).
func (c *cli) login(cmd *cobra.Command, ap *app.App, agent string, paste bool) error {
	var err error
	in := cmd.InOrStdin()
	// ask reads a token until ctx is done: the one of the branch that asks.
	ask := func(ctx context.Context) func(string) (string, error) {
		return func(prompt string) (string, error) { return readSecret(ctx, in, c.stderr, prompt) }
	}
	name := harness.Claude
	if paste {
		if agent != "" {
			h, err := harness.Get(agent)
			if err != nil {
				return fmt.Errorf("--agent: %w", err)
			}
			if h.Name() != harness.Claude {
				return errors.New("--paste stores a Claude Code token; Antigravity logs in with atl harness login antigravity")
			}
		}
		err = ap.PasteToken(ask(cmd.Context()), "Paste the token from `claude setup-token` (it is not shown) and press Enter: ")
	} else {
		// The terminal closing (SIGHUP) cancels the login like ctrl-c:
		// the tmux session and its container are removed, and so is
		// agy's scratch home (it may hold a login), instead of atl
		// dying and leaving them.
		ctx, stop := signal.NotifyContext(cmd.Context(), syscall.SIGHUP)
		defer stop()
		// With the sandbox on, the login runs in a throwaway
		// container: the agent need not be on the host.
		if ap.Sandbox, err = sandbox.FromEnv(); err != nil {
			return err
		}
		noTerm := !isTerminal(os.Stdin) || !isTerminal(c.stdout)
		if noTerm && agent == "" {
			return errors.New("atl harness login runs the login (claude setup-token, or agy) in tmux and needs a terminal; " +
				"to store a Claude Code token you already have, use atl harness login claude --paste")
		}
		if name, err = ap.TokenAgent(ctx, agent); err != nil {
			return err
		}
		if name == harness.Antigravity && ap.Sandbox == nil {
			fmt.Fprintln(c.stdout, "The sandbox is off: Antigravity sessions run your own agy, which uses your own login in ~/.gemini. "+
				"Log in there (run agy); atl has nothing to store.")
			return nil
		}
		if noTerm {
			if name == harness.Antigravity {
				return errors.New("atl harness login runs agy's login in tmux and needs a terminal")
			}
			return errors.New("atl harness login runs claude setup-token in tmux and needs a terminal; " +
				"to store a token you already have, use atl harness login claude --paste")
		}
		if name == harness.Antigravity {
			fmt.Fprintln(c.stdout, "Running agy in a throwaway container: sign in with Google (personal account) or use a Google Cloud project (work account), then /quit agy.")
			if err := ap.AgyLogin(ctx, c.runOnTerminal); err != nil {
				return err
			}
			fmt.Fprintf(c.stdout, "Antigravity login stored in %s. Task containers get its token read-only (new ones; a running "+
				"container is replaced once its sessions end): every task's agent can read it and act as your Google account "+
				"within its scope.\n", ap.Paths.AgyAuthDir())
			return nil
		}
		var auto bool
		auto, err = ap.SetupToken(ctx, c.runOnTerminal, ask(ctx))
		if err == nil && auto {
			fmt.Fprintln(c.stdout, "Read the token from claude setup-token's screen.")
		}
	}
	if err != nil {
		return err
	}
	fmt.Fprintf(c.stdout, "Claude Code token stored in %s. Sandboxed sessions use it while CLAUDE_CODE_OAUTH_TOKEN "+
		"and ANTHROPIC_API_KEY are unset; it lasts a year (atl doctor shows its age).\n", ap.Paths.ClaudeToken())
	return nil
}

// readSecret prints prompt to w and reads one line from in: from a terminal
// without echo, else as it comes (at most 64 KiB). It gives up when ctx is
// done (untilDone), the terminal's echo back on.
func readSecret(ctx context.Context, in io.Reader, w io.Writer, prompt string) (string, error) {
	fmt.Fprint(w, prompt)
	if f, ok := in.(*os.File); ok && isTerminal(f) {
		old, stateErr := term.GetState(f.Fd())
		b, err := untilDone(ctx, func() ([]byte, error) { return term.ReadPassword(f.Fd()) })
		if ctx.Err() != nil && stateErr == nil {
			_ = term.Restore(f.Fd(), old)
		}
		fmt.Fprintln(w)
		return string(b), err
	}
	line, err := readLine(ctx, bufio.NewReader(io.LimitReader(in, 64<<10)))
	fmt.Fprintln(w)
	if err != nil && !(errors.Is(err, io.EOF) && line != "") {
		if errors.Is(err, io.EOF) {
			return "", errors.New("no token given")
		}
		return "", err
	}
	return strings.TrimRight(line, "\r\n"), nil
}
