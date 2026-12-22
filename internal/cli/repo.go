package cli

import (
	"errors"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/andreujuanc/atelier/internal/app"
)

func (c *cli) repoCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "repo",
		Short: "Add repos to a task or remove them, list the repos in $ATL_REPOS, pin a repo's origin",
		Args:  args(cobra.NoArgs),
		RunE:  func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
	}
	cmd.AddCommand(c.repoAddCmd(), c.repoRmCmd(), c.repoLsCmd(), c.repoPinCmd())
	return cmd
}

func (c *cli) repoAddCmd() *cobra.Command {
	var noFetch, forceRestart bool
	cmd := &cobra.Command{
		Use:   "add <task> <repo>[:rw|ro]... [--no-fetch] [--force-restart]",
		Short: "Add repos to an open task (rw: worktree on atl/<slug>), restarting its sessions; prints slug, repo, mode and path",
		Long: "Add repos to an open task (rw: worktree on atl/<slug>); prints slug, repo, mode and path per repo added.\n\n" +
			"Running sessions cannot see a repo added under them (sandboxed: their container cannot get a new mount;\n" +
			"ro: the agent gets it at launch), so when the task has any, atl closes them, adds the repos and resumes the\n" +
			"same conversations in a new container. While things run in the task (an agent working or waiting for a\n" +
			"permission answer, commands, background processes, shells) it refuses and changes nothing, unless\n" +
			"--force-restart, which ends them.",
		Args: args(cobra.MinimumNArgs(2)),
		RunE: func(cmd *cobra.Command, a []string) error {
			var repos []app.RepoArg
			for _, s := range a[1:] {
				ra, err := parseRepoArg("repo", s)
				if err != nil {
					return err
				}
				repos = append(repos, ra)
			}
			ap, err := c.App()
			if err != nil {
				return err
			}
			// As atl repo rm: the restart may kill the window this runs in.
			defer catchHangup()()
			res, err := ap.AddRepos(cmd.Context(), a[0], repos, app.AddOpts{NoFetch: noFetch, Force: forceRestart})
			var busy *app.BusyError
			if errors.As(err, &busy) {
				return fmt.Errorf("%w\nwait for them to finish, or pass --force-restart to end them", err)
			}
			var errs []error
			if res != nil {
				for _, ra := range res.Added {
					for _, r := range res.Task.Repos {
						if r.Name == strings.TrimSpace(ra.Name) {
							fmt.Fprintf(c.stdout, "%s\t%s\t%s\t%s\n", res.Task.Slug, r.Name, r.Mode, ap.RepoPathFor(res.Task, r))
						}
					}
				}
				errs = res.Failed
			}
			return errors.Join(append(errs, err)...) // the repos that failed, then the resume's error
		},
	}
	cmd.Flags().BoolVar(&noFetch, "no-fetch", false, "do not fetch origin before branching (rw; a repo with no origin remote is never fetched and starts from a local branch)")
	cmd.Flags().BoolVar(&forceRestart, "force-restart", false, "restart the task's sessions even while things run in it (ends them)")
	return cmd
}

func (c *cli) repoRmCmd() *cobra.Command {
	var yes, force, forceRestart bool
	cmd := &cobra.Command{
		Use:   "rm <task> <repo>... [--yes] [--force] [--force-restart]",
		Short: "Remove repos from an open task (rw: its worktree and branch atl/<slug> are deleted), restarting its sessions; prints slug, repo and mode",
		Long: "Remove repos from an open task; prints slug, repo and mode per repo removed. An rw repo has its\n" +
			"worktree and its task branch deleted: atl shows first, per rw repo, how many files have uncommitted\n" +
			"changes and how many commits are not pushed, and asks (--yes: it does not; needed when stdin is not a\n" +
			"terminal). Deleting uncommitted changes or unpushed commits needs --force, and deletes no more than was\n" +
			"shown. A task keeps at least one repo: close it (atl status <task> done) instead.\n\n" +
			"Running sessions would go on seeing a repo removed under them (sandboxed: their container keeps its\n" +
			"mounts; ro: the agent got it at launch), so when the task has any, atl closes them, removes the repos and\n" +
			"resumes the same conversations in a new container. While things run in the task it refuses and changes\n" +
			"nothing, unless --force-restart, which ends them.",
		Args: args(cobra.MinimumNArgs(2)),
		RunE: func(cmd *cobra.Command, a []string) error {
			for _, s := range a[1:] {
				if strings.Contains(s, ":") {
					return usagef("repo %q: give the name only (no :rw or :ro)", s)
				}
			}
			ap, err := c.App()
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			p, err := ap.PlanRemove(ctx, a[0], a[1:], 0)
			if err != nil {
				return err
			}
			what := "removing " + strings.Join(a[1:], ", ") + " from task " + p.Task.Slug
			if err := c.confirmPlan(cmd, p, yes, force, what, fmt.Errorf("nothing removed from task %s", p.Task.Slug)); err != nil {
				return err
			}
			// Restarting the task's sessions kills their windows: run from
			// one of them, this process gets its SIGHUP and would die with
			// the sessions closed.
			defer catchHangup()()
			res, err := ap.RemoveRepos(ctx, p, app.RemoveOpts{Force: force, ForceRestart: forceRestart})
			var busy *app.BusyError
			if errors.As(err, &busy) {
				return fmt.Errorf("%w\nwait for them to finish, or pass --force-restart to end them", err)
			}
			if res != nil {
				for _, r := range res.Removed {
					fmt.Fprintf(c.stdout, "%s\t%s\t%s\n", res.Task.Slug, r.Name, r.Mode)
				}
			}
			return err
		},
	}
	f := cmd.Flags()
	f.BoolVarP(&yes, "yes", "y", false, "do not ask before deleting a worktree (needed when stdin is not a terminal)")
	f.BoolVar(&force, "force", false, "remove the repos even though that deletes uncommitted changes and unpushed commits")
	f.BoolVar(&forceRestart, "force-restart", false, "restart the task's sessions even while things run in it (ends them)")
	return cmd
}

func (c *cli) repoLsCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "ls",
		Short: "List the git repos in $ATL_REPOS, one per line",
		Args:  args(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			ap, err := c.App()
			if err != nil {
				return err
			}
			names, err := ap.AvailableRepos(cmd.Context())
			if err != nil {
				return err
			}
			for _, n := range names {
				fmt.Fprintln(c.stdout, n)
			}
			return nil
		},
	}
}

func (c *cli) repoPinCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "pin <repo>...",
		Short: "Pin each repo's origin anew from its config (accept a changed origin URL, or a first one, for atl push/fetch)",
		Args:  args(cobra.MinimumNArgs(1)),
		RunE: func(cmd *cobra.Command, a []string) error {
			ap, err := c.App()
			if err != nil {
				return err
			}
			// Pin every repo it can, reporting each one that fails.
			var errs []error
			for _, name := range a {
				old, had, now, err := ap.RepinOrigin(cmd.Context(), name)
				if err != nil {
					errs = append(errs, err)
					continue
				}
				switch {
				case !had:
					fmt.Fprintf(c.stdout, "%s: pinned %s\n", name, now)
				case old.Equal(now):
					fmt.Fprintf(c.stdout, "%s: pinned %s (unchanged)\n", name, now)
				default:
					fmt.Fprintf(c.stdout, "%s: pinned %s (was %s)\n", name, now, old)
				}
			}
			return errors.Join(errs...)
		},
	}
}
