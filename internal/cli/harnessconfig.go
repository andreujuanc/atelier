package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/andreujuanc/atelier/internal/app"
	"github.com/andreujuanc/atelier/internal/harness"
	"github.com/andreujuanc/atelier/internal/image"
	"github.com/andreujuanc/atelier/internal/textutil"
	"github.com/andreujuanc/atelier/internal/workspace"
)

// atl harness config and update: a harness's settings ([harnesses.<name>]
// keys, applied when a session launches) and the latest releases of the
// workspace's harnesses (a rebuild of its image). See docs/harness.md.

func (c *cli) harnessConfigCmd() *cobra.Command {
	var argList, unset []string
	cmd := &cobra.Command{
		Use:   "config <name> [model=X] [env.KEY=VAL]... [--arg=A]... [--unset model|args|env|env.KEY]...",
		Short: "Show or set a harness's settings: its model, more arguments, environment variables",
		Long: "Show (no settings given) or set harness <name>'s settings, the keys of its [harnesses.<name>] table\n" +
			"in the workspace's atelier.toml. They apply when a session launches, new or resumed; no image\n" +
			"rebuild is needed: new sessions use them, running ones on their next resume or restart.\n\n" +
			"  model=X        the model (passed as --model=X; not in args)\n" +
			"  env.KEY=VAL    a variable of its sessions' environment: plain settings, never secrets (login\n" +
			"                 variables and credentials are refused: atl harness login, or set them where\n" +
			"                 atl runs)\n" +
			"  --arg=A        more arguments (repeat it: the list replaces the one there), after atl's own\n" +
			"                 and the model's; write one that starts with a dash as --arg=--verbose\n" +
			"  --unset X      remove model, args, env (all of it) or env.KEY\n\n" +
			"atl sets some variables itself (ATL_*, DOCKER_*, HOME, PATH, CLAUDE_CONFIG_DIR, ...) and picks\n" +
			"the conversation (--resume, --continue, ...): those are refused. agy takes no positional\n" +
			"argument: its args must be options. The harness must be enabled (atl harness add); with a\n" +
			"user-managed image ([sandbox] image), it must be installed there. When a refused setting\n" +
			"written by hand keeps the workspace from loading, this still shows and edits the file.",
		Example: "  atl harness config claude model=opus env.DISABLE_TELEMETRY=1\n" +
			"  atl harness config claude --arg=--verbose --arg=--append-system-prompt --arg='Be brief.'\n" +
			"  atl harness config agy --unset model",
		Args: args(cobra.MinimumNArgs(1)),
		RunE: func(cmd *cobra.Command, a []string) error {
			n, err := harnessArg(a[0])
			if err != nil {
				return err
			}
			setArgs := cmd.Flags().Changed("arg")
			if len(a) == 1 && !setArgs && len(unset) == 0 {
				ap, err := c.pathsApp()
				if se := (*workspace.SettingsError)(nil); errors.As(err, &se) {
					// As written, then why the workspace does not load.
					if s, err := workspace.UncheckedSettings(se.Dir, n); err == nil {
						c.printSettings(se.Dir, n, s)
					}
					return se
				}
				if err != nil {
					return err
				}
				if ap.Workspace == nil || ap.Workspace.Workspace == nil {
					return fmt.Errorf("no workspace: a harness's settings are in the workspace's %s (pass --workspace)", workspace.File)
				}
				s, err := ap.HarnessSettings(n)
				if err != nil {
					return err
				}
				c.printSettings(ap.Workspace.Dir, n, s)
				return nil
			}
			ap, err := c.App()
			if se := (*workspace.SettingsError)(nil); errors.As(err, &se) {
				return c.repairSettings(se, n, a[1:], argList, setArgs, unset)
			}
			if err != nil {
				return err
			}
			cur, err := ap.HarnessSettings(n)
			if err != nil {
				return err
			}
			next, err := editSettings(cur, a[1:], argList, setArgs, unset)
			if err != nil {
				return err
			}
			ap.Out = c.stdout // a table it adds first
			err = ap.SetHarnessSettings(cmd.Context(), n, next)
			ap.Out = c.stderr
			if err != nil {
				return err
			}
			c.saved(n, cur, next, ap.AtlCommand())
			c.printSettings(ap.Workspace.Dir, n, next)
			return nil
		},
	}
	cmd.Flags().StringArrayVar(&argList, "arg", nil, "an argument for its command line (repeatable; replaces the list); --arg=--verbose for one with a dash")
	cmd.Flags().StringArrayVar(&unset, "unset", nil, "remove a setting: model, args, env or env.KEY (repeatable)")
	return cmd
}

// editSettings returns cur with what atl harness config was given: kv,
// its model=X and env.KEY=VAL arguments; argList, the --arg values (when
// setArgs: they replace the list); unset, the --unset values. A setting
// both set and unset, or one it does not know, is a usage error.
func editSettings(cur harness.Settings, kv, argList []string, setArgs bool, unset []string) (harness.Settings, error) {
	next := harness.Settings{Model: cur.Model, Args: slices.Clone(cur.Args), Env: maps.Clone(cur.Env)}
	set := map[string]bool{}
	for _, x := range kv {
		k, v, ok := strings.Cut(x, "=")
		switch name, isEnv := strings.CutPrefix(k, "env."); {
		case !ok:
			return cur, usagef("%q: give model=X or env.KEY=VAL (--arg for arguments)", x)
		case k == "model" && v == "":
			return cur, usagef("model=: give a model, or --unset model")
		case k == "model":
			next.Model = v
		case isEnv && name != "":
			if next.Env == nil {
				next.Env = map[string]string{}
			}
			next.Env[name] = v
		default:
			return cur, usagef("%q: unknown setting %s (model=X, env.KEY=VAL; --arg for arguments)", x, k)
		}
		set[k] = true
	}
	if setArgs {
		next.Args, set["args"] = argList, true
	}
	for _, u := range unset {
		name, isEnv := strings.CutPrefix(u, "env.")
		switch {
		case u == "model":
			next.Model = ""
		case u == "args":
			next.Args = nil
		case u == "env":
			next.Env = nil
		case isEnv && name != "":
			delete(next.Env, name)
		default:
			return cur, usagef("--unset %s: give model, args, env or env.KEY", u)
		}
		for k := range set {
			if k == u || (u == "env" && strings.HasPrefix(k, "env.")) {
				return cur, usagef("%s: both set and unset", k)
			}
		}
	}
	if len(next.Env) == 0 {
		next.Env = nil
	}
	return next, nil
}

// repairSettings is atl harness config setting harness n's settings when
// the workspace does not load for a setting it refuses (se, written by
// hand): it edits the file as it is (workspace.UncheckedSettings), without
// the app, whose workspace is what fails, so that atl can remove what it
// refuses. The table must be there already (nothing to enable or
// install), and n's new settings must pass. The workspace must load
// afterwards, or that is the error (another refused setting).
func (c *cli) repairSettings(se *workspace.SettingsError, n harness.Name, kv, argList []string, setArgs bool, unset []string) error {
	cur, err := workspace.UncheckedSettings(se.Dir, n)
	if err != nil {
		return err
	}
	next, err := editSettings(cur, kv, argList, setArgs, unset)
	if err != nil {
		return err
	}
	if err := harness.CheckSettings(harness.MustGet(n), next); err != nil {
		return err
	}
	if err := workspace.SetHarnessSettings(se.Dir, string(n), next); err != nil {
		return err
	}
	c.saved(n, cur, next, "atl")
	c.printSettings(se.Dir, n, next)
	_, err = workspace.ReadConfig(se.Dir)
	return err
}

// saved says what atl harness config did to harness n's settings, cur
// before and next now; atl is the command line that runs atl (with its
// workspace).
func (c *cli) saved(n harness.Name, cur, next harness.Settings, atl string) {
	if next.Equal(cur) {
		fmt.Fprintln(c.stdout, "Nothing changed.")
		return
	}
	fmt.Fprintf(c.stdout, "Saved. New %s sessions use them; running ones on their next resume or restart (%s restart <task>). No rebuild needed.\n",
		harness.Product(n), atl)
}

// installedVersions returns the version of each harness r's image has,
// nil if one is unknown (or the image is): what atl harness update
// compares before and after its build.
func installedVersions(r app.HarnessReport) map[harness.Name]string {
	if !r.Present || r.Err != "" {
		return nil
	}
	out := map[harness.Name]string{}
	for _, h := range r.Harnesses {
		if !h.Installed {
			continue
		}
		if h.Version == "" {
			return nil
		}
		out[h.Name] = h.Version
	}
	return out
}

// printSettings prints harness n's settings s in workspace dir, one line
// each, "-" for none: what atl harness config shows.
func (c *cli) printSettings(dir string, n harness.Name, s harness.Settings) {
	fmt.Fprintf(c.stdout, "%s settings ([harnesses.%s] in %s):\n", harness.Label(n), n, filepath.Join(dir, workspace.File))
	dash := func(v string) string {
		if v == "" {
			return "- (none)"
		}
		return textutil.Sanitize(v)
	}
	var env []string
	for _, k := range slices.Sorted(maps.Keys(s.Env)) {
		env = append(env, k+"="+s.Env[k])
	}
	fmt.Fprintf(c.stdout, "  model: %s\n", dash(s.Model))
	fmt.Fprintf(c.stdout, "  args:  %s\n", dash(harness.QuoteArgs(s.Args)))
	fmt.Fprintf(c.stdout, "  env:   %s\n", dash(harness.QuoteArgs(env)))
}

func (c *cli) harnessUpdateCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "update",
		Short: "Rebuild the workspace's image with the latest release of each harness, then offer a restart of affected tasks",
		Long: "Rebuild the workspace's own image with the latest release of each harness it enables: Claude\n" +
			"Code is fetched anew (as atl image build --update) and the Antigravity CLI's current release is\n" +
			"looked up (a new one rebuilds Claude Code too: agy installs first); the rest of the image stays\n" +
			"cached. Then it shows the versions installed and removes the old image once no container uses\n" +
			"it. Same versions as before and the same image: \"no new release\", and that is all. Else it\n" +
			"offers to restart the tasks still on the old image (without a terminal: atl restart --stale).\n" +
			"Refused for a user-managed image ([sandbox] image) and with the sandbox off.",
		Args: args(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			ap, err := c.App()
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			if err := ap.CheckHarnessEdit(ctx); err != nil {
				return err
			}
			before, _ := ap.HarnessReport(ctx, true)
			if err := c.rebuild(ctx, ap, func(ctx context.Context, _ image.Options) error { return ap.UpdateHarnesses(ctx) }); err != nil {
				return err
			}
			// The versions of the new image (probed by its ID: nothing of
			// the old one's is reused).
			after, err := ap.HarnessReport(ctx, true)
			if err == nil {
				for _, h := range after.Harnesses {
					if h.Installed {
						v := h.Version
						if v == "" {
							v = "version unknown"
						}
						fmt.Fprintf(c.stdout, "%s: %s\n", harness.Label(h.Name), textutil.Sanitize(v))
					}
				}
			}
			if v := installedVersions(before); v != nil && maps.Equal(v, installedVersions(after)) {
				if after.ImageID == before.ImageID {
					fmt.Fprintln(c.stdout, "No new release: the image is unchanged.")
					return nil
				}
				// Rebuilt all the same (a layer's cache missed): its
				// tasks are on an older image, if not an older release.
				fmt.Fprintln(c.stdout, "No new release, but the image was rebuilt (the same versions).")
			}
			in, ask := bufio.NewReader(cmd.InOrStdin()), promptable(cmd.InOrStdin(), c.stdout)
			return c.offerRestart(ctx, ap, in, ask)
		},
	}
}
