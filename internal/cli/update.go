package cli

import (
	"fmt"
	"runtime"

	"github.com/spf13/cobra"

	"github.com/andreujuanc/atelier/internal/sandbox"
	"github.com/andreujuanc/atelier/internal/update"
	"github.com/andreujuanc/atelier/internal/version"
)

func (c *cli) versionCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "print atl's version (the release tag, or dev for a local build)",
		Args:  args(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			fmt.Fprintln(c.stdout, version.String())
			return nil
		},
	}
}

func (c *cli) updateCmd() *cobra.Command {
	var check, force bool
	cmd := &cobra.Command{
		Use:   "update [--check] [--force]",
		Short: "replace atl with its latest release (signed with the release key, checksum checked)",
		Long: "Replaces the running atl binary (on macOS, and the Linux companion task containers\n" +
			"run) with the latest release from GitHub, once the release's SHA256SUMS.sig checks\n" +
			"out with the release key built into atl and the binaries' checksums are the signed\n" +
			"ones. Without the sandbox, hooks and the status line run the new binary at once; the\n" +
			"TUI and running gates keep the old one until they restart (the TUI restarts itself\n" +
			"when you update from it: U). Sandboxed tasks get it the next time a session starts\n" +
			"in them. A companion $ATL_CONTAINER_BIN names is yours, and left alone.\n\n" +
			"A local build (version dev) is only replaced with --force.",
		Args: args(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			u := update.New()
			cur := version.Current()
			rel, err := u.Latest(cmd.Context())
			if err != nil {
				return err
			}
			newer := version.Newer(cur, rel.Tag)
			if check {
				switch {
				case newer:
					fmt.Fprintf(c.stdout, "atl %s → %s available: atl update\n", cur, rel.Tag)
				case cur == version.Dev:
					fmt.Fprintf(c.stdout, "atl %s (a local build); latest release %s\n", version.String(), rel.Tag)
				default:
					fmt.Fprintf(c.stdout, "atl %s is up to date\n", cur)
				}
				return nil
			}
			if !newer && !force {
				if cur == version.Dev {
					return fmt.Errorf("this atl is a local build (%s); atl update --force replaces it with release %s", version.String(), rel.Tag)
				}
				fmt.Fprintf(c.stdout, "atl %s is up to date\n", cur)
				return nil
			}
			target, err := update.Target()
			if err != nil {
				return err
			}
			fmt.Fprintf(c.stderr, "downloading atl %s …\n", rel.Tag)
			if err := u.Install(cmd.Context(), rel, target); err != nil {
				return err
			}
			what, kept := target, u.KeptCompanion()
			if sandbox.Companion && kept == "" {
				what += " and its Linux companion " + sandbox.CompanionPath(target, runtime.GOARCH)
			}
			fmt.Fprintf(c.stdout, "updated %s: %s → %s (the TUI and gates use it when they restart, sandboxed tasks at their next session)\n", what, cur, rel.Tag)
			if kept != "" {
				fmt.Fprintf(c.stdout, "not updated: the Linux companion %s, which $%s names: yours to build from the same atl (sessions refuse it while it does not match)\n",
					kept, sandbox.ContainerBinVar)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&check, "check", false, "only say whether a newer release exists")
	cmd.Flags().BoolVar(&force, "force", false, "install the latest release even over a local build or the same version")
	return cmd
}
