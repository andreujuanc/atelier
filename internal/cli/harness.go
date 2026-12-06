package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/andreujuanc/atelier/internal/app"
	"github.com/andreujuanc/atelier/internal/harness"
	"github.com/andreujuanc/atelier/internal/image"
	"github.com/andreujuanc/atelier/internal/sandbox"
	"github.com/andreujuanc/atelier/internal/workspace"
)

// harnessCmd manages the workspace's harnesses (agent CLIs): which its
// image has ([harnesses.*] in atelier.toml), their logins, settings and
// updates, and the default. See docs/harness.md.
func (c *cli) harnessCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "harness",
		Short: "List, add, remove, log in, configure, update and choose the default of the workspace's harnesses (agent CLIs)",
		Args:  args(cobra.NoArgs),
		RunE:  func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
	}
	cmd.AddCommand(c.harnessLsCmd(), c.harnessAddCmd(), c.harnessRmCmd(), c.harnessLoginCmd(), c.harnessConfigCmd(), c.harnessDefaultCmd(),
		c.harnessUpdateCmd())
	return cmd
}

// harnessArg reads a harness name or alias given as an argument.
func harnessArg(name string) (harness.Name, error) {
	h, err := harness.Get(name)
	if err != nil {
		return "", usageError{err}
	}
	return h.Name(), nil
}

func (c *cli) harnessLsCmd() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "ls [--json]",
		Short: "Show each harness: status, installed version, login, default; and the tasks still on an older image",
		Long: "Show each harness's status in the workspace: ready; not installed; not logged in; enabled, rebuild\n" +
			"needed (in [harnesses.*], not in the image); in image, not enabled; or shared legacy image, rebuild\n" +
			"to move (the workspace has no own image yet). Then its version in the image, how it logs in, the\n" +
			"default, and the open tasks whose container is on an older image (atl restart --stale).",
		Args: args(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			ap, err := c.App()
			if err != nil {
				return err
			}
			r, err := ap.HarnessReport(cmd.Context(), true)
			if err != nil {
				return err
			}
			if asJSON {
				enc := json.NewEncoder(c.stdout)
				enc.SetIndent("", "  ")
				return enc.Encode(r)
			}
			c.printHarnessReport(ap, r)
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print it as JSON")
	return cmd
}

func (c *cli) printHarnessReport(ap *app.App, r app.HarnessReport) {
	atl := ap.AtlCommand()
	switch {
	case !r.Sandbox:
		fmt.Fprintln(c.stdout, "sandbox: off ($ATL_SANDBOX=off): sessions run the harnesses on PATH, with your own logins")
	case r.Legacy:
		fmt.Fprintf(c.stdout, "image: %s (shared legacy image: rebuild to move to %s with %s image build)\n", r.Image, r.Own, atl)
	case r.Custom:
		fmt.Fprintf(c.stdout, "image: %s (user-managed: [sandbox] image)\n", r.Image)
	case r.Image != "" && !r.Present:
		fmt.Fprintf(c.stdout, "image: %s (not built: %s image build)\n", r.Image, atl)
	case r.Image != "":
		fmt.Fprintf(c.stdout, "image: %s\n", r.Image)
	}
	tw := tabwriter.NewWriter(c.stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "HARNESS\tSTATUS\tVERSION\tLOGIN\tDEFAULT")
	dash := func(s string) string {
		if s == "" {
			return "-"
		}
		return sanitize(s)
	}
	for _, h := range r.Harnesses {
		def := ""
		if h.Default {
			def = "yes (" + r.DefaultFrom + ")"
		}
		login := h.Login
		if !h.LoggedIn && login == "" {
			login = "no"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", h.Name, h.State, dash(h.Version), dash(login), dash(def))
	}
	tw.Flush()
	for _, h := range r.Harnesses {
		if h.Warning != "" {
			fmt.Fprintf(c.stdout, "warning: %s: %s\n", h.Name, sanitize(h.Warning))
		}
	}
	if r.Default == "" {
		fmt.Fprintf(c.stdout, "default: none (%s harness default <name> sets one)\n", atl)
	} else if r.DefaultFrom == "$"+harness.EnvVar {
		fmt.Fprintf(c.stdout, "default: %s from $%s in your environment, which overrides harness in %s\n", r.Default, harness.EnvVar, workspace.File)
	}
	if len(r.Stale) > 0 {
		fmt.Fprintf(c.stdout, "tasks still on an older image: %s (%s restart --stale)\n", strings.Join(r.Stale, ", "), atl)
	}
	if r.Err != "" {
		fmt.Fprintf(c.stdout, "error: %s\n", sanitize(r.Err))
	}
}

func (c *cli) harnessAddCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "add <name>",
		Short: "Enable a harness: add [harnesses.<name>], rebuild the workspace's image, log in, offer the default and a restart of affected tasks",
		Long: "Enable harness <name> (claude, antigravity) in the workspace: add [harnesses.<name>] to its\n" +
			"atelier.toml, rebuild its image (unless it has the harness already), log in if needed, offer to\n" +
			"make it the default, and offer to restart the tasks whose container is on the old image. Steps\n" +
			"already done are skipped: running it twice is safe. Without a terminal it asks nothing and\n" +
			"prints what is left to run. Refused for a custom image ([sandbox] image: user-managed).",
		Args: args(cobra.ExactArgs(1)),
		RunE: func(cmd *cobra.Command, a []string) error {
			n, err := harnessArg(a[0])
			if err != nil {
				return err
			}
			ap, err := c.App()
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			if err := ap.CheckHarnessEdit(ctx); err != nil {
				return err
			}
			// The tables the move from the shared image would write
			// first: its own table would stop that move, dropping the
			// shared image's other harnesses.
			ap.Out = c.stdout
			_, err = ap.MigrateHarnesses(ctx)
			ap.Out = c.stderr
			if err != nil {
				return err
			}
			added, err := ap.EnableHarness(n)
			if err != nil {
				return err
			}
			if added {
				fmt.Fprintf(c.stdout, "Enabled %s: [harnesses.%s] in %s.\n", harness.Label(n), n, workspace.File)
			} else {
				fmt.Fprintf(c.stdout, "%s is enabled already.\n", harness.Label(n))
			}
			r, err := ap.HarnessReport(ctx, false)
			if err != nil {
				return err
			}
			rebuild := func(h app.HarnessInfo) bool { return h.State == app.HarnessRebuildNeeded }
			if r.Legacy || !r.Present || slices.ContainsFunc(r.Harnesses, rebuild) {
				if err := c.rebuild(ctx, ap, ap.BuildImage); err != nil {
					return err
				}
			} else {
				fmt.Fprintf(c.stdout, "The image %s has it already: no rebuild.\n", r.Image)
			}
			in := bufio.NewReader(cmd.InOrStdin())
			ask := promptable(cmd.InOrStdin(), c.stdout)
			if _, ok := ap.HarnessLogin(n); !ok {
				if !ask {
					fmt.Fprintf(c.stdout, "Next: %s harness login %s (%s is not logged in for task sessions).\n", ap.AtlCommand(), n, harness.Product(n))
				} else if err := c.login(cmd, ap, string(n), false); err != nil {
					return err
				}
			}
			if r.Default != n {
				switch {
				case !ask:
					fmt.Fprintf(c.stdout, "To make it the default (preselected for new sessions): %s harness default %s\n", ap.AtlCommand(), n)
				case confirm(ctx, in, c.stdout, "Make "+harness.Product(n)+" the default harness (preselected for new sessions)?"):
					if err := c.setDefault(ap, string(n)); err != nil {
						return err
					}
				}
			}
			return c.offerRestart(ctx, ap, in, ask)
		},
	}
}

func (c *cli) harnessRmCmd() *cobra.Command {
	var yes bool
	cmd := &cobra.Command{
		Use:   "rm <name> [--yes]",
		Short: "Disable a harness: remove [harnesses.<name>] and rebuild the workspace's image without it",
		Long: "Disable harness <name> in the workspace: remove [harnesses.<name>] from its atelier.toml and\n" +
			"rebuild its image without it, then offer to restart the tasks on the old image. Refused while\n" +
			"live sessions run in it, and for the last harness the workspace enables. Stopped sessions of it\n" +
			"would be orphaned (a session only resumes in its own harness, after atl harness add): they are\n" +
			"listed and it asks first (--yes: do not ask; without a terminal, --yes is needed). Removing the\n" +
			"default harness clears the default. Refused for a custom image ([sandbox] image: user-managed).",
		Args: args(cobra.ExactArgs(1)),
		RunE: func(cmd *cobra.Command, a []string) error {
			n, err := harnessArg(a[0])
			if err != nil {
				return err
			}
			ap, err := c.App()
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			if err := ap.CheckHarnessEdit(ctx); err != nil {
				return err
			}
			in, ask := bufio.NewReader(cmd.InOrStdin()), promptable(cmd.InOrStdin(), c.stdout)
			// Every check and question first: nothing is written until
			// they pass. In legacy mode with no table, the shared image's
			// harnesses are written first (MigrateHarnesses): otherwise
			// the first build would bring n back.
			enabled, migrate, err := ap.PlannedHarnesses(ctx)
			if err != nil {
				return err
			}
			planned := app.UnionAgents(enabled, migrate)
			told := false // said it builds the workspace's own image
			if !slices.Contains(planned, n) {
				r, err := ap.HarnessReport(ctx, false)
				if err != nil {
					return err
				}
				if !r.Present || !r.Info(n).Installed {
					fmt.Fprintf(c.stdout, "%s is not enabled; nothing to do.\n", harness.Label(n))
					return nil
				}
				if r.Legacy {
					fmt.Fprintf(c.stdout, "%s is not enabled, but the shared image %s the workspace runs on has it: building the workspace's own image %s without it.\n", harness.Label(n), r.Image, ap.OwnImage())
					told = true
				} else {
					fmt.Fprintf(c.stdout, "%s is not enabled, but the image %s has it: rebuilding without it.\n", harness.Label(n), r.Image)
				}
			} else if err := ap.CheckRemovable(n, planned); err != nil {
				return err
			}
			live, stopped, err := ap.HarnessSessions(ctx, n)
			if err != nil {
				return err
			}
			if len(live) > 0 {
				return fmt.Errorf("%s runs in live sessions: %s; quit them first, then run this again", harness.Label(n), joinSessions(live))
			}
			if len(stopped) > 0 {
				fmt.Fprintf(c.stdout, "These stopped sessions run in %s and could not be resumed without it (until %s harness add %s): %s\n",
					harness.Product(n), ap.AtlCommand(), n, joinSessions(stopped))
				switch {
				case yes:
				case !ask:
					return errors.New("not removed: pass --yes to remove it anyway")
				case !confirm(ctx, in, c.stdout, "Remove "+harness.Product(n)+" anyway?"):
					fmt.Fprintln(c.stdout, "Not removed.")
					return nil
				}
			}
			if len(migrate) > 0 {
				ap.Out = c.stdout
				_, err := ap.MigrateHarnesses(ctx)
				ap.Out = c.stderr
				if err != nil {
					return err
				}
			}
			removed, cleared, err := ap.DisableHarness(n)
			if err != nil {
				return err
			}
			if removed {
				fmt.Fprintf(c.stdout, "Disabled %s: [harnesses.%s] removed from %s.\n", harness.Label(n), n, workspace.File)
			}
			if cleared {
				fmt.Fprintf(c.stdout, "It was the default harness: cleared (harness in %s).\n", workspace.File)
				c.warnEnvHarness(ap)
			}
			if _, legacy, err := ap.WorkspaceImage(ctx); err == nil && legacy && !told {
				fmt.Fprintf(c.stdout, "The workspace runs on the shared image %s: building its own image %s.\n", sandbox.DefaultImage, ap.OwnImage())
			}
			if err := c.rebuild(ctx, ap, ap.BuildImageAsEnabled); err != nil {
				return err
			}
			return c.offerRestart(ctx, ap, in, ask)
		},
	}
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "remove it even if stopped sessions run in it")
	return cmd
}

func (c *cli) harnessLoginCmd() *cobra.Command {
	var paste bool
	cmd := &cobra.Command{
		Use:   "login <name> [--paste]",
		Short: "Log in harness <name> for sandboxed sessions: a Claude Code token (claude setup-token), or Antigravity's Google login",
		Long:  "Log in harness <name> (claude, antigravity) for sandboxed sessions (atl token is the older name).\n\n" + loginLong,
		Args:  args(cobra.ExactArgs(1)),
		RunE: func(cmd *cobra.Command, a []string) error {
			n, err := harnessArg(a[0])
			if err != nil {
				return err
			}
			ap, err := c.pathsApp() // the database is not needed
			if err != nil {
				return err
			}
			return c.login(cmd, ap, string(n), paste)
		},
	}
	cmd.Flags().BoolVar(&paste, "paste", false, "claude: store a token you already have instead of running claude setup-token")
	return cmd
}

func (c *cli) harnessDefaultCmd() *cobra.Command {
	var unset bool
	cmd := &cobra.Command{
		Use:   "default [<name>|--unset]",
		Short: "Show, set or unset the workspace's default harness (harness in atelier.toml)",
		Long: "Show, set (<name>) or unset (--unset) the workspace's default harness, harness in atelier.toml:\n" +
			"preselected when a new session asks which harness (the TUI's picker, the prompt on a terminal),\n" +
			"and the one it runs when there is nobody to ask. It never hides the other ready harnesses.\n" +
			"$ATL_HARNESS set in your environment overrides it (it says so).",
		Args: args(cobra.MaximumNArgs(1)),
		RunE: func(cmd *cobra.Command, a []string) error {
			if unset && len(a) == 1 {
				return usagef("give a harness or --unset, not both")
			}
			ap, err := c.pathsApp()
			if err != nil {
				return err
			}
			switch {
			case unset:
				return c.setDefault(ap, "")
			case len(a) == 1:
				n, err := harnessArg(a[0])
				if err != nil {
					return err
				}
				if err := c.setDefault(ap, string(n)); err != nil {
					return err
				}
				// Only the sandbox installs harnesses from [harnesses.*].
				if sb, err := sandbox.FromEnv(); err == nil && sb != nil && ap.ManagedImage() {
					if enabled, err := ap.EnabledHarnesses(); err == nil && !slices.Contains(enabled, n) {
						fmt.Fprintf(c.stderr, "atl: warning: %s is not enabled in this workspace: %s harness add %s\n", harness.Label(n), ap.AtlCommand(), n)
					}
				}
				return nil
			}
			r, err := ap.HarnessReport(cmd.Context(), false)
			if err != nil {
				return err
			}
			if r.Default == "" {
				fmt.Fprintln(c.stdout, "none")
			} else {
				fmt.Fprintf(c.stdout, "%s\t%s\n", r.Default, r.DefaultFrom)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&unset, "unset", false, "remove the default")
	return cmd
}

// setDefault sets the workspace's default harness to name ("": unsets
// it) and says so, warning when $ATL_HARNESS overrides it.
func (c *cli) setDefault(ap *app.App, name string) error {
	env, err := ap.SetDefaultHarness(name)
	if err != nil {
		return err
	}
	if name == "" {
		fmt.Fprintf(c.stdout, "No default harness (harness removed from %s).\n", workspace.File)
	} else {
		fmt.Fprintf(c.stdout, "Default harness: %s (harness in %s).\n", harness.Label(harness.Name(name)), workspace.File)
	}
	if env {
		c.warnEnvHarness(ap)
	}
	return nil
}

// warnEnvHarness warns when $ATL_HARNESS in the user's environment
// overrides harness in atelier.toml.
func (c *cli) warnEnvHarness(ap *app.App) {
	if name, ok := ap.HarnessEnvOverride(); ok {
		fmt.Fprintf(c.stderr, "atl: warning: $%s=%s in your environment overrides harness in %s: change or unset it there\n",
			harness.EnvVar, name, workspace.File)
	}
}

// rebuild runs build (app.BuildImage, app.BuildImageAsEnabled) of the
// workspace's image, docker's output on stdout.
func (c *cli) rebuild(ctx context.Context, ap *app.App, build func(context.Context, image.Options) error) error {
	ap.Out, ap.ImageUser = c.stdout, imageUser
	defer func() { ap.Out = c.stderr }()
	return build(ctx, image.Options{})
}

// offerRestart lists the open tasks whose container is on an older image
// (app.StaleTasks) and, when ask (a terminal), offers to restart them now
// (app.RestartTask, never forced: busy ones are listed with the command
// to run later); without one it prints that command.
func (c *cli) offerRestart(ctx context.Context, ap *app.App, in *bufio.Reader, ask bool) error {
	stale, err := ap.StaleTasks(ctx)
	if err != nil {
		fmt.Fprintf(c.stderr, "atl: warning: %v\n", err)
	}
	if len(stale) == 0 {
		return nil
	}
	slugs := make([]string, len(stale))
	for i, t := range stale {
		slugs[i] = t.Slug
	}
	fmt.Fprintf(c.stdout, "Tasks still on the old image: %s.\n", strings.Join(slugs, ", "))
	if !ask {
		fmt.Fprintf(c.stdout, "Restart them onto the new one with: %s restart --stale\n", ap.AtlCommand())
		return nil
	}
	if !confirm(ctx, in, c.stdout, "Restart them now (their sessions are resumed in a new container)?") {
		fmt.Fprintf(c.stdout, "Later: %s restart --stale\n", ap.AtlCommand())
		return nil
	}
	// Restarting kills the tasks' windows: run from one of them, this
	// process gets its SIGHUP (as atl restart).
	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	defer signal.Stop(hup)
	var busy []string
	var errs []error
	for _, slug := range slugs {
		res, err := ap.RestartTask(ctx, slug, false)
		var b *app.BusyError
		switch {
		case errors.As(err, &b):
			busy = append(busy, slug)
			errs = append(errs, err)
		case err != nil:
			errs = append(errs, err)
		default:
			fmt.Fprintf(c.stdout, "restarted %s (%d session(s) resumed)\n", slug, res.Resumed)
		}
	}
	if len(busy) > 0 {
		errs = append(errs, fmt.Errorf("restart once they finish: %s restart %s (or pass --force-restart to end them)", ap.AtlCommand(), strings.Join(busy, " ")))
	}
	return errors.Join(errs...)
}

// confirm asks question on w and reads a yes/no answer from in: yes only
// for y or yes; no on anything else, at EOF or once ctx is done.
func confirm(ctx context.Context, in *bufio.Reader, w io.Writer, question string) bool {
	fmt.Fprintf(w, "%s [y/N] ", question)
	line, err := readLine(ctx, in)
	if err != nil && line == "" {
		fmt.Fprintln(w)
		return false
	}
	a := strings.ToLower(strings.TrimSpace(line))
	return a == "y" || a == "yes"
}

// joinSessions joins sessions as task/session, with commas.
func joinSessions(ss []app.HarnessSession) string {
	s := make([]string, len(ss))
	for i, x := range ss {
		s[i] = x.String()
	}
	return strings.Join(s, ", ")
}
