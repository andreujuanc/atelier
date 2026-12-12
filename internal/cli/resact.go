package cli

import (
	"errors"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/andreujuanc/atelier/internal/app"
	"github.com/andreujuanc/atelier/internal/resource"
)

// The atl res commands that change Docker (docs/resources.md, CLI): stop,
// start and rm of single objects of the inventory, and prune. rm and
// prune follow atl status: the plan on stderr, a question there, --yes off
// a terminal; declined, nothing changes and atl exits 1.

// resKinds are the kinds --kind takes.
var resKinds = []resource.Kind{resource.KindContainer, resource.KindNetwork, resource.KindVolume, resource.KindImage, resource.KindWorktree}

// parseKind is --kind's value: "" (any) or one of resKinds.
func parseKind(s string) (resource.Kind, error) {
	if s == "" {
		return "", nil
	}
	for _, k := range resKinds {
		if string(k) == s {
			return k, nil
		}
	}
	names := make([]string, len(resKinds))
	for i, k := range resKinds {
		names[i] = string(k)
	}
	return "", usagef("--kind %q: want one of %s", s, strings.Join(names, ", "))
}

const resRefHelp = "<ref> is a full or 12+ character ID, a name, or an image ref; only objects atl res ls lists\n" +
	"are found, and --kind settles a name two kinds share."

// resStopStartCmd is atl res stop and atl res start: a container a task
// created, with no question.
func (c *cli) resStopStartCmd(op app.ResourceOp) *cobra.Command {
	var kind string
	short, long := "Stop a container a task created (kept)",
		"Stop a container a task created (docker stop of its full ID); it is kept. A task's own\n"+
			"container is refused: atl suspend, atl res free or atl restart take it. "
	if op == app.ResourceStart {
		short, long = "Start a stopped container a task created",
			"Start a stopped container an open task created (docker start of its full ID), the task's\n"+
				"gate first when the sandbox is on. A task's own container is refused: a session start\n"+
				"starts it. "
	}
	cmd := &cobra.Command{
		Use:   string(op) + " <ref> [--kind K]",
		Short: short,
		Long:  long + resRefHelp,
		Args:  args(cobra.ExactArgs(1)),
		RunE: func(cmd *cobra.Command, a []string) error {
			k, err := parseKind(kind)
			if err != nil {
				return err
			}
			ap, err := c.App()
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			o, err := ap.ResolveResource(ctx, a[0], k)
			if err != nil {
				return err
			}
			p, err := ap.PlanResource(ctx, op, []resource.Object{o})
			if err != nil {
				return err
			}
			out, err := ap.ResourceAction(ctx, p)
			if out != "" {
				fmt.Fprintln(c.stdout, out)
			}
			return err
		},
	}
	cmd.Flags().StringVar(&kind, "kind", "", "the kind of object <ref> names: container")
	return cmd
}

func (c *cli) resRmCmd() *cobra.Command {
	var kind string
	var yes bool
	cmd := &cobra.Command{
		Use:   "rm <ref>... [--kind K] [--yes]",
		Short: "Remove containers, networks, volumes or images of the workspace's tasks (asks first)",
		Long: "Remove objects of this workspace's tasks: a container (stopped first if it runs, then\n" +
			"docker rm -v), a network (the task container disconnected first), a volume, an image (only\n" +
			"the tags the task pulled it by or built in its namespace: Docker deletes it with its last\n" +
			"tag). Nothing is forced: what a container uses is kept and told as \"in use, kept\". A\n" +
			"task's own container, the shared images and worktrees are refused. It asks first; off a\n" +
			"terminal it needs --yes. " + resRefHelp,
		Args: args(cobra.MinimumNArgs(1)),
		RunE: func(cmd *cobra.Command, a []string) error {
			k, err := parseKind(kind)
			if err != nil {
				return err
			}
			ap, err := c.App()
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			var objs []resource.Object
			for _, ref := range a {
				o, err := ap.ResolveResource(ctx, ref, k)
				if err != nil {
					return err
				}
				objs = append(objs, o)
			}
			p, err := ap.PlanResource(ctx, app.ResourceRm, objs)
			if err != nil {
				return err
			}
			if err := c.confirmPlan(cmd, p, yes, false, "atl res rm", errors.New("nothing removed")); err != nil {
				return err
			}
			out, err := ap.ResourceAction(ctx, p)
			if out != "" {
				fmt.Fprintln(c.stdout, out)
			}
			return err
		},
	}
	cmd.Flags().StringVar(&kind, "kind", "", "the kind of object each <ref> names: container, network, volume or image")
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "do not ask first (needed when stdin is not a terminal)")
	return cmd
}

func (c *cli) resPruneCmd() *cobra.Command {
	var dryRun, yes, asJSON bool
	cmd := &cobra.Command{
		Use:   "prune [--dry-run] [--yes] [--json]",
		Short: "Remove what finished tasks left on Docker, and the workspace's images no container uses (asks first)",
		Long: "Clean up: each finished task (closed, or in the backlog with no live session) that still has\n" +
			"Docker objects has them removed as its status change would have (containers, networks,\n" +
			"volumes, built images, its run dir and gate log; its tmux session killed), its status\n" +
			"unchanged, as forcibly as that change would; one with a running container, a live session\n" +
			"or a running gate is skipped. Then each image of the workspace's tasks loses the\n" +
			"tags they pulled or built it by (docker image rm, never forced): Docker keeps an image a\n" +
			"container uses. Open tasks' containers and volumes, worktrees and conversations are never\n" +
			"touched. It lists what goes and asks first; off a terminal it needs --yes. --dry-run only\n" +
			"lists. --json prints the result as JSON (sizes in bytes).",
		Args: args(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			ap, err := c.App()
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			p, err := ap.PlanPrune(ctx)
			if err != nil {
				return err
			}
			slugs, err := c.taskSlugs(cmd, ap)
			if err != nil {
				return err
			}
			if dryRun || !p.Confirm() {
				if asJSON {
					return c.printJSON(planJSON(p, dryRun, slugs))
				}
				for _, l := range p.Lines() {
					fmt.Fprintln(c.stdout, l)
				}
				if !p.Confirm() {
					fmt.Fprintln(c.stdout, "nothing to prune")
				}
				return nil
			}
			if err := c.confirmPlan(cmd, p, yes, false, "atl res prune", errors.New("nothing pruned")); err != nil {
				return err
			}
			// A pruned task's tmux session goes: run from a window of it,
			// this process gets its SIGHUP.
			defer catchHangup()()
			res, err := ap.Prune(ctx, p)
			if res == nil {
				return err
			}
			if asJSON {
				if perr := c.printJSON(resultJSON(res, slugs)); perr != nil {
					return perr
				}
			} else {
				fmt.Fprintln(c.stdout, res.Summary())
				for _, s := range res.Skipped {
					fmt.Fprintf(c.stderr, "atl: skipped task %s: %s\n", s.Task.Slug, s.Reason)
				}
			}
			return err
		},
	}
	f := cmd.Flags()
	f.BoolVar(&dryRun, "dry-run", false, "only list what would be removed")
	f.BoolVarP(&yes, "yes", "y", false, "do not ask first (needed when stdin is not a terminal)")
	f.BoolVar(&asJSON, "json", false, "print JSON")
	return cmd
}

// taskSlugs are the slugs of every task of the workspace, by ID.
func (c *cli) taskSlugs(cmd *cobra.Command, ap *app.App) (map[int64]string, error) {
	tasks, err := ap.Store.ListTasks(cmd.Context())
	if err != nil {
		return nil, err
	}
	slugs := map[int64]string{}
	for _, t := range tasks {
		slugs[t.ID] = t.Slug
	}
	return slugs, nil
}

// `atl res prune --json` prints one object:
//
//	{"dry_run":false,"removed":[object],"kept":[{"object":object,"reason":"in use"}],
//	 "skipped":[{"task":"…","reason":"…"}],"failed":[{"task":"…","object":object,"error":"…"}],
//	 "freed_bytes":n}
//
// An object is as in atl res --json. With --dry-run (or nothing to do),
// removed is what the prune would remove (the finished tasks' objects and
// the images it tries) and freed_bytes what they take as far as known. kept
// has an image still there after it, and why: "in use", "other tags" (it lost the
// workspace's tags and keeps others), "tagged since" or "tag gone". failed has a task whose removal
// failed (object null) or an object (task ""). The lists are never null.
type jsonPrune struct {
	DryRun     bool              `json:"dry_run"`
	Removed    []any             `json:"removed"`
	Kept       []jsonPruneKept   `json:"kept"`
	Skipped    []jsonPruneSkip   `json:"skipped"`
	Failed     []jsonPruneFailed `json:"failed"`
	FreedBytes int64             `json:"freed_bytes"`
}

type jsonPruneKept struct {
	Object any    `json:"object"`
	Reason string `json:"reason"`
}

type jsonPruneSkip struct {
	Task   string `json:"task"`
	Reason string `json:"reason"`
}

type jsonPruneFailed struct {
	Task   string `json:"task"`
	Object any    `json:"object"`
	Error  string `json:"error"`
}

func newJSONPrune(dryRun bool) jsonPrune {
	return jsonPrune{DryRun: dryRun, Removed: []any{}, Kept: []jsonPruneKept{}, Skipped: []jsonPruneSkip{}, Failed: []jsonPruneFailed{}}
}

// planJSON is plan p as atl res prune --json prints it before any change.
func planJSON(p *app.PrunePlan, dryRun bool, slugs map[int64]string) jsonPrune {
	out := newJSONPrune(dryRun)
	for _, t := range p.Tasks {
		for _, o := range t.Objects {
			out.Removed = append(out.Removed, jsonObject(o, slugs))
		}
		out.FreedBytes += t.Size
	}
	for _, i := range p.Images {
		out.Removed = append(out.Removed, jsonObject(i.Image, slugs))
		if i.Image.Size > 0 {
			out.FreedBytes += i.Image.Size
		}
	}
	for _, s := range p.Skipped {
		out.Skipped = append(out.Skipped, jsonPruneSkip{Task: s.Task.Slug, Reason: s.Reason})
	}
	return out
}

// resultJSON is the result r as atl res prune --json prints it.
func resultJSON(r *app.PruneResult, slugs map[int64]string) jsonPrune {
	out := newJSONPrune(false)
	for _, o := range r.Removed {
		out.Removed = append(out.Removed, jsonObject(o, slugs))
	}
	for _, k := range r.Kept {
		out.Kept = append(out.Kept, jsonPruneKept{Object: jsonObject(k.Object, slugs), Reason: k.Reason})
	}
	for _, s := range r.Skipped {
		out.Skipped = append(out.Skipped, jsonPruneSkip{Task: s.Task.Slug, Reason: s.Reason})
	}
	for _, f := range r.Failed {
		jf := jsonPruneFailed{Task: f.Task, Error: f.Err.Error()}
		if f.Object != nil {
			jf.Object = jsonObject(*f.Object, slugs)
		}
		out.Failed = append(out.Failed, jf)
	}
	out.FreedBytes = r.Freed
	return out
}

// suspendCmd is atl suspend: a task's release at app.ReleaseRuntime, its
// status unchanged (docs/resources.md, "Release levels"). It follows atl
// status: the plan on stderr when something runs, a question there, --yes
// off a terminal; declined, nothing changes and atl exits 1.
func (c *cli) suspendCmd() *cobra.Command {
	var yes bool
	cmd := &cobra.Command{
		Use:   "suspend <task> [--yes]",
		Short: "Give back a task's CPU and memory: end its sessions (resumable) and stop its containers (kept); atl resume brings it back",
		Long: "Suspend an open task, its status unchanged: its sessions end (resumable: their windows close,\n" +
			"the conversations stay), its container stops (kept, with what is installed in it), its\n" +
			"gate stops, then the containers it created that run (kept). Its tmux session, volumes,\n" +
			"worktrees and images stay; nothing is removed. When something runs it lists what ending it\n" +
			"loses and asks first; off a terminal it needs --yes. atl resume <task> brings the sessions\n" +
			"back, starting the same container; atl res free <task> frees its disk.",
		Args: args(cobra.ExactArgs(1)),
		RunE: func(cmd *cobra.Command, a []string) error {
			ap, err := c.App()
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			t, err := ap.Store.ResolveTask(ctx, a[0])
			if err != nil {
				return err
			}
			p, err := ap.PlanRelease(ctx, t, app.ReleaseRuntime, app.ReleaseOpts{})
			if err != nil {
				return err
			}
			if err := c.confirmPlan(cmd, p, yes, false, "atl suspend "+t.Slug, fmt.Errorf("task %s: nothing suspended", t.Slug)); err != nil {
				return err
			}
			// Its sessions' windows close: run from one of them, this
			// process gets its SIGHUP.
			defer catchHangup()()
			res, err := ap.ReleaseReport(ctx, p)
			if res != nil {
				fmt.Fprintln(c.stdout, res.Summary())
			}
			return err
		},
	}
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "do not ask before ending sessions (needed when stdin is not a terminal)")
	return cmd
}

// resFreeCmd is atl res free: a task's release at app.ReleaseContainers,
// suspending it first when something runs, its status unchanged; with
// --volumes its volumes go too. One plan, one question, as atl status.
func (c *cli) resFreeCmd() *cobra.Command {
	var volumes, yes, asJSON bool
	cmd := &cobra.Command{
		Use:   "free <task> [--volumes] [--yes] [--json]",
		Short: "Free a task's disk: suspend it if anything runs, then remove its containers (asks first)",
		Long: "Free the disk of an open task, its status unchanged: when something runs it is suspended first\n" +
			"(as atl suspend), then its containers are removed (docker rm -v, never forced: with what was\n" +
			"installed in them and their anonymous volumes). Its volumes, networks, worktrees,\n" +
			"conversations and images are kept. --volumes also removes its volumes, and their data: those\n" +
			"that carry its Docker tag and the anonymous ones it made (docker volume rm, never forced: one\n" +
			"a container uses is kept), measuring their sizes first. It lists what goes and asks first;\n" +
			"off a terminal it needs --yes. --json prints the result as JSON (sizes in bytes). atl resume\n" +
			"<task> brings the sessions back, in a new container made from the image.",
		Args: args(cobra.ExactArgs(1)),
		RunE: func(cmd *cobra.Command, a []string) error {
			ap, err := c.App()
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			t, err := ap.Store.ResolveTask(ctx, a[0])
			if err != nil {
				return err
			}
			o := app.ReleaseOpts{Volumes: volumes}
			if err := ap.CheckRelease(t, app.ReleaseContainers, o); err != nil {
				return err
			}
			if volumes {
				// A disk pass, for the sizes of the volumes the plan lists.
				if _, err := ap.CollectResources(ctx, true); err != nil {
					fmt.Fprintf(c.stderr, "atl: warning: the volumes' sizes: %s\n", oneLine(err.Error()))
				}
			}
			p, err := ap.PlanRelease(ctx, t, app.ReleaseContainers, o)
			if err != nil {
				return err
			}
			if err := c.confirmPlan(cmd, p, yes, false, "atl res free "+t.Slug, fmt.Errorf("task %s: nothing freed", t.Slug)); err != nil {
				return err
			}
			// Suspending it first closes its sessions' windows: run from
			// one of them, this process gets its SIGHUP.
			defer catchHangup()()
			res, err := ap.ReleaseReport(ctx, p)
			if res == nil {
				return err
			}
			if asJSON {
				slugs, serr := c.taskSlugs(cmd, ap)
				if serr != nil {
					return errors.Join(err, serr)
				}
				if perr := c.printJSON(freeJSON(res, slugs)); perr != nil {
					return errors.Join(err, perr)
				}
			} else {
				fmt.Fprintln(c.stdout, res.Summary())
			}
			return err
		},
	}
	f := cmd.Flags()
	f.BoolVar(&volumes, "volumes", false, "also remove the task's volumes, and their data")
	f.BoolVarP(&yes, "yes", "y", false, "do not ask first (needed when stdin is not a terminal)")
	f.BoolVar(&asJSON, "json", false, "print JSON")
	return cmd
}

// freeJSON is the result r of atl res free as --json prints it, in the
// shape of atl res prune --json's: removed, the containers and volumes
// removed; kept, those kept ("in use", or "not in the plan": made after
// it); failed, an object's failure or the task's (object null); skipped is
// always empty, dry_run false.
func freeJSON(r *app.ReleaseResult, slugs map[int64]string) jsonPrune {
	return resultJSON(&app.PruneResult{Removed: r.Removed, Kept: r.Kept, Failed: r.Failed, Freed: r.Freed, Partial: r.Partial}, slugs)
}
