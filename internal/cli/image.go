package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/andreujuanc/atelier/internal/app"
	"github.com/andreujuanc/atelier/internal/harness"
	"github.com/andreujuanc/atelier/internal/image"
	"github.com/andreujuanc/atelier/internal/sandbox"
	"github.com/andreujuanc/atelier/internal/workspace"
)

// imageCmd builds and inspects the workspace's task image (app.BuildImage,
// app.ImageStatus). The command lines are a stable contract: the
// first-run setup runs them.
func (c *cli) imageCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "image",
		Short: "Build or inspect the task image (what task sessions run in)",
		Args:  args(cobra.NoArgs),
		RunE:  func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
	}
	cmd.AddCommand(c.imageBuildCmd(), c.imageStatusCmd())
	return cmd
}

// imageApp returns an App for the image commands: the workspace's if there
// is one (its [sandbox] image names the task image), else one without
// paths (the image is then $ATL_SANDBOX_IMAGE's, or atelier-task).
func (c *cli) imageApp() (*app.App, error) {
	if c.app != nil {
		return c.app, nil
	}
	if err := c.applyWorkspace(); err != nil {
		var none *workspace.NoneError
		if !errors.As(err, &none) {
			return nil, err
		}
		return &app.App{Out: c.stderr, Now: time.Now}, nil
	}
	return c.pathsApp()
}

// imageUser is who atl image build builds for; tests replace it.
var imageUser = image.CurrentUser

func (c *cli) imageBuildCmd() *cobra.Command {
	var (
		agents, base       string
		update, yes, force bool
	)
	cmd := &cobra.Command{
		Use:   "build [--agents LIST] [--base REF] [--update] [--force] [--yes]",
		Short: "Build the workspace's task image for you, with the harnesses (agent CLIs) it enables",
		Long: "Build the workspace's task image for the user running atl: atelier's published base image (pulled\n" +
			"first) plus your user and the agent CLIs (harnesses) sessions run. No checkout of atelier is\n" +
			"needed: the Dockerfile is built into atl.\n\n" +
			"A workspace's image is its own, " + sandbox.DefaultImage + "-<workspace>, with the harnesses its [harnesses.<name>]\n" +
			"tables in atelier.toml enable (atl harness add/rm change them; a build after editing them by\n" +
			"hand applies them, keeping Docker's cache). A workspace without its own image yet runs on the\n" +
			"shared " + sandbox.DefaultImage + ": its first build moves it (with no table yet, enabling every harness that\n" +
			"image has); with no harness to enable at all it asks which on a terminal (else Claude Code, or the default harness).\n" +
			"--agents enables those harnesses too (it never disables one). The workspace's old images no\n" +
			"container uses are removed afterwards.\n\n" +
			"With [sandbox] image ($ATL_SANDBOX_IMAGE) it builds that image instead (one atl did not build, a\n" +
			"custom image, is refused unless --force); without a workspace, the shared " + sandbox.DefaultImage + ". Those\n" +
			"get --agents: claude, antigravity (agy), a list (commas or blanks), or all; without it atl asks\n" +
			"on a terminal, otherwise (and with --yes) it installs those the image has now plus the default\n" +
			"harness, else Claude Code.\n\n" +
			"--base builds on another base image (a release of atl uses the one it was released with, by\n" +
			"digest; a development build uses atelier-base, which ./build-images builds).\n" +
			"--update fetches the current Claude Code even if Docker has a cached one (the Antigravity CLI's\n" +
			"current version is looked up on every build). Running task containers keep the old image\n" +
			"until they are restarted (atl restart --stale) or replaced (docs/sandbox.md).",
		Args: args(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			var hs []harness.Name
			var err error
			if cmd.Flags().Changed("agents") {
				if hs, err = image.ParseAgents(agents); err != nil {
					return usagef("--agents: %v", err)
				}
			}
			ap, err := c.imageApp()
			if err != nil {
				return err
			}
			ask := !yes && isTerminal(os.Stdin) && isTerminal(c.stdout)
			if ap.ManagedImage() {
				// The tables say; asked only when they say nothing and
				// there is nothing to move from the shared image.
				enabled, migrate, err := ap.PlannedHarnesses(cmd.Context())
				if err != nil {
					return err
				}
				if hs == nil && len(enabled) == 0 && len(migrate) == 0 {
					def := ap.DefaultImageAgents(app.ImageStatus{})
					if hs = def; ask {
						fmt.Fprintf(c.stdout, "Workspace %s enables no harness yet ([harnesses.<name>] in %s).\n", c.ws.Name, workspace.File)
						if hs, err = image.AskAgents(cmd.Context(), cmd.InOrStdin(), c.stdout, def); err != nil {
							return err
						}
					}
				}
			} else if hs == nil {
				st, err := ap.ImageStatus(cmd.Context())
				if err != nil {
					return err
				}
				def := ap.DefaultImageAgents(st)
				if hs = def; ask {
					if note := image.SharedNote(st.Tag); note != "" {
						fmt.Fprintf(c.stdout, "Building %s: %s.\n", st.Tag, note)
					}
					if hs, err = image.AskAgents(cmd.Context(), cmd.InOrStdin(), c.stdout, def); err != nil {
						return err
					}
				}
			}
			ap.Out, ap.ImageUser = c.stdout, imageUser
			if err := ap.BuildImage(cmd.Context(), image.Options{Base: base, Harnesses: hs, Update: update, Force: force}); err != nil {
				return err
			}
			if ap.ManagedImage() {
				if hs, err = ap.EnabledHarnesses(); err != nil {
					return err
				}
			}
			c.printNext(cmd.Context(), ap, hs)
			return nil
		},
	}
	cmd.Flags().StringVar(&agents, "agents", "", "harnesses to enable (a workspace's own image) or install (another): claude, antigravity (agy), a list, or all")
	cmd.Flags().StringVar(&base, "base", "", "the base image to build on (default: the one this atl was released with)")
	cmd.Flags().BoolVar(&update, "update", false, "fetch the current Claude Code even if a cached layer has one")
	cmd.Flags().BoolVar(&force, "force", false, "replace an image of that name that atl did not build")
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "do not ask: without --agents, the default harnesses")
	return cmd
}

// printNext prints, after a build of the task image with harnesses hs,
// what is left: a login for each of them not logged in (app.HarnessLogin),
// and restarting the tasks still on an older image (app.StaleTasks, when
// the database can be opened). Nothing when nothing is left.
func (c *cli) printNext(ctx context.Context, ap *app.App, hs []harness.Name) {
	if ap.Sandbox == nil {
		// imageApp leaves it unset; the logins are those of task sessions.
		ap.Sandbox, _ = sandbox.FromEnv()
	}
	var next []string
	atl := ap.AtlCommand()
	for _, n := range hs {
		if _, ok := ap.HarnessLogin(n); !ok {
			next = append(next, atl+" harness login "+string(n)+" ("+harness.Product(n)+" is not logged in for task sessions)")
		}
	}
	if stale := c.staleTasks(ctx); len(stale) > 0 {
		next = append(next, atl+" restart --stale ("+strconv.Itoa(len(stale))+" task(s) still on an older image: "+strings.Join(stale, ", ")+")")
	}
	if len(next) > 0 {
		fmt.Fprintf(c.stdout, "Next: %s.\n", strings.Join(next, "; "))
	}
}

// staleTasks are the slugs of the open tasks whose container is on an
// older image (app.StaleTasks); none when that cannot be told (no
// workspace, no database, Docker failing).
func (c *cli) staleTasks(ctx context.Context) []string {
	if c.ws == nil || c.ws.Workspace == nil {
		return nil
	}
	ap, err := c.openApp()
	if err != nil || ap.Sandbox == nil {
		return nil
	}
	tasks, _ := ap.StaleTasks(ctx)
	var out []string
	for _, t := range tasks {
		out = append(out, t.Slug)
	}
	return out
}

func (c *cli) imageStatusCmd() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "status [--json]",
		Short: "Show the workspace's task image: present, ID, atl-built, agent CLIs in it, the base image atl builds on",
		Long: "Show the workspace's task image: its name, whether it is on the Docker daemon, its ID, the agent\n" +
			"CLIs on a session's PATH in it, and the base image atl image build would use. It exits 1 when\n" +
			"the image is missing or something could not be found out (error).",
		Args: args(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			ap, err := c.imageApp()
			if err != nil {
				return err
			}
			st, err := ap.ImageStatus(cmd.Context())
			if err != nil {
				return err
			}
			if asJSON {
				enc := json.NewEncoder(c.stdout)
				enc.SetIndent("", "  ")
				if err := enc.Encode(st); err != nil {
					return err
				}
			} else {
				printImageStatus(c, st)
			}
			if !st.Present || st.Err != "" {
				return exitCodeError{exitErr}
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print it as JSON")
	return cmd
}

func printImageStatus(c *cli, st app.ImageStatus) {
	tag := st.Tag
	if st.Legacy {
		tag += " (shared legacy image: this workspace has no own image yet; atl image build moves it to " + st.Own + ")"
	} else if note := image.SharedNote(st.Tag); note != "" {
		tag += " (shared: " + note + ")"
	}
	fmt.Fprintf(c.stdout, "image:     %s\n", tag)
	if len(st.Enabled) > 0 {
		fmt.Fprintf(c.stdout, "enabled:   %s ([harnesses.*] in %s)\n", harnessLabels(st.Enabled), workspace.File)
	}
	if st.Present {
		fmt.Fprintf(c.stdout, "present:   yes (%s)\n", st.ID)
		if !st.AtlBuilt {
			fmt.Fprintf(c.stdout, "built by:  not atl image build (a custom image, or one built before atl labelled its images)\n")
		}
		labels := make([]string, len(st.Harnesses))
		for i, h := range st.Harnesses {
			labels[i] = harness.Label(h)
		}
		if len(labels) == 0 {
			labels = []string{"none"}
		}
		fmt.Fprintf(c.stdout, "harnesses: %s\n", strings.Join(labels, ", "))
	} else {
		fmt.Fprintf(c.stdout, "present:   no (build it with: atl image build)\n")
	}
	base := st.BaseRef
	if base == "" {
		base = "none (" + image.NoBaseError{}.Error() + ")"
	}
	fmt.Fprintf(c.stdout, "base:      %s\n", base)
	if st.Err != "" {
		fmt.Fprintf(c.stdout, "error:     %s\n", sanitize(st.Err))
	}
}

// harnessLabels joins the labels of names: "Claude Code (claude),
// Antigravity (agy)".
func harnessLabels(names []harness.Name) string {
	labels := make([]string, len(names))
	for i, n := range names {
		labels[i] = harness.Label(n)
	}
	return strings.Join(labels, ", ")
}
