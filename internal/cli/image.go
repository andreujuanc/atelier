package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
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
		Short: "Build the workspace's task image for you, with the agent CLIs you pick",
		Long: "Build the workspace's task image for the user running atl: atelier's published base image (pulled\n" +
			"first) plus your user and the agent CLIs sessions run. No checkout of atelier is needed: the\n" +
			"Dockerfile is built into atl.\n\n" +
			"The image is the workspace's [sandbox] image ($ATL_SANDBOX_IMAGE), else " + sandbox.DefaultImage + ": the task image\n" +
			"of every workspace without [sandbox] image, which a build here rebuilds for all of them.\n" +
			"An image of that name that atl did not build (a custom image) is refused unless --force.\n\n" +
			"--agents picks the agent CLIs: claude, antigravity (agy), a list (commas or blanks), or all.\n" +
			"Without it atl asks on a terminal; otherwise (and with --yes) it installs those the image has\n" +
			"now plus the workspace's harness, else Claude Code.\n" +
			"--base builds on another base image (a release of atl uses the one it was released with, by\n" +
			"digest; a development build uses atelier-base, which ./build-images builds).\n" +
			"--update fetches the current Claude Code even if Docker has a cached one (the Antigravity CLI's\n" +
			"current version is looked up on every build). Running task containers keep the old image\n" +
			"until they are replaced (docs/sandbox.md).",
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
			if hs == nil {
				st, err := ap.ImageStatus(cmd.Context())
				if err != nil {
					return err
				}
				def := ap.DefaultImageAgents(st)
				if !yes && isTerminal(os.Stdin) && isTerminal(c.stdout) {
					if note := image.SharedNote(st.Tag); note != "" {
						fmt.Fprintf(c.stdout, "Building %s: %s.\n", st.Tag, note)
					}
					if hs, err = image.AskAgents(cmd.Context(), cmd.InOrStdin(), c.stdout, def); err != nil {
						return err
					}
				} else {
					hs = def
				}
			}
			ap.Out, ap.ImageUser = c.stdout, imageUser
			if err := ap.BuildImage(cmd.Context(), image.Options{Base: base, Harnesses: hs, Update: update, Force: force}); err != nil {
				return err
			}
			// hs are the agent CLIs the image was just built with: a
			// login for each of them.
			var next []string
			atl := ap.AtlCommand()
			for _, h := range hs {
				switch h {
				case harness.Claude:
					next = append(next, atl+" token --agent claude (a Claude Code token for task sessions)")
				case harness.Antigravity:
					next = append(next, atl+" token --agent antigravity (your Google login for Antigravity sessions)")
				}
			}
			fmt.Fprintf(c.stdout, "Next: %s.\n", strings.Join(next, "; "))
			return nil
		},
	}
	cmd.Flags().StringVar(&agents, "agents", "", "agent CLIs to install: claude, antigravity (agy), a list, or all (default: the image's now, plus the workspace's harness)")
	cmd.Flags().StringVar(&base, "base", "", "the base image to build on (default: the one this atl was released with)")
	cmd.Flags().BoolVar(&update, "update", false, "fetch the current Claude Code even if a cached layer has one")
	cmd.Flags().BoolVar(&force, "force", false, "replace an image of that name that atl did not build")
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "do not ask: without --agents, the default agent CLIs")
	return cmd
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
	if note := image.SharedNote(st.Tag); note != "" {
		tag += " (shared: " + note + ")"
	}
	fmt.Fprintf(c.stdout, "image:     %s\n", tag)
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
