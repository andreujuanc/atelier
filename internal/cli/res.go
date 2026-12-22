package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/term"
	"github.com/spf13/cobra"

	"github.com/andreujuanc/atelier/internal/app"
	"github.com/andreujuanc/atelier/internal/model"
	"github.com/andreujuanc/atelier/internal/resource"
	"github.com/andreujuanc/atelier/internal/sandbox"
)

// resSeedTimeout bounds the ledger seeding atl res runs after it has
// printed (docs/resources.md, "Seeding the ledgers").
const resSeedTimeout = 5 * time.Second

// resCmd is `atl res`: what the workspace's tasks hold on Docker and on
// disk, and what it costs (docs/resources.md, CLI). Its commands here only
// read: ls, logs and shell run no docker command that changes anything;
// stop, start, rm, prune and free (resact.go) change Docker, rm, prune and
// free once confirmed. Like every command that opens the database, they
// are refused in a task container (insideContainer, and the app's
// outsideSandbox for logs, shell and the releases); the assistant's gate
// does not run them (res is not in sandbox.AssistantCommands).
func (c *cli) resCmd() *cobra.Command {
	var disk, asJSON bool
	cmd := &cobra.Command{
		Use:   "res [ls|stop|start|rm|prune|free|logs|shell] [<task>] [--disk] [--json]",
		Short: "Show what each task holds on Docker and on disk, and what it costs (default: ls)",
		Long:  resLsLong,
		Args:  args(cobra.MaximumNArgs(1)),
		RunE: func(cmd *cobra.Command, a []string) error {
			return c.resList(cmd, a, disk, asJSON)
		},
	}
	resListFlags(cmd, &disk, &asJSON)

	var lsDisk, lsJSON bool
	ls := &cobra.Command{
		Use:   "ls [<task>] [--disk] [--json]",
		Short: "List the tasks' containers, networks, volumes, images and worktrees, with CPU, memory and sizes",
		Long:  resLsLong,
		Args:  args(cobra.MaximumNArgs(1)),
		RunE: func(cmd *cobra.Command, a []string) error {
			return c.resList(cmd, a, lsDisk, lsJSON)
		},
	}
	resListFlags(ls, &lsDisk, &lsJSON)
	cmd.AddCommand(ls, c.resStopStartCmd(app.ResourceStop), c.resStopStartCmd(app.ResourceStart), c.resRmCmd(),
		c.resPruneCmd(), c.resFreeCmd(), c.resLogsCmd(), c.resShellCmd())
	return cmd
}

const resLsLong = "List what this workspace's tasks hold: their containers (state, CPU, memory), networks,\n" +
	"volumes, the images they pulled, built or ran, and the disk of their rw worktrees; then the\n" +
	"shared images atl runs its own containers from. Open tasks come first, then finished ones\n" +
	"(closed, or in the backlog with no live session) that still have Docker objects.\n\n" +
	"A TOTAL line comes first: the whole workspace, CPU as a share of the host's CPUs, memory\n" +
	"against the host's, and DISK (container writable layers, volumes, images, worktrees; each\n" +
	"image once). With <task> only that task is listed, without the TOTAL line. CPU and memory are\n" +
	"one docker stats sample. Sizes of containers, volumes and worktrees are measured only with\n" +
	"--disk: without it they show as ? and DISK is a lower bound (≥…?).\n\n" +
	"The table fits the terminal's width (names cut with …, columns left out when narrow); piped,\n" +
	"nothing is cut. --json prints it all as JSON (stable; sizes in bytes, null when unknown).\n" +
	"When Docker cannot be reached, what can be is shown, the error goes to stderr, and atl exits 0.\n" +
	"A subcommand wins over a task of that name: list task \"logs\" with atl res ls logs."

func resListFlags(cmd *cobra.Command, disk, asJSON *bool) {
	cmd.Flags().BoolVar(disk, "disk", false, "also measure the sizes of containers, volumes and worktrees (slower)")
	cmd.Flags().BoolVar(asJSON, "json", false, "print JSON")
}

// resList is atl res ls: one inventory (app.App.CollectResources), printed,
// then the ledger seeding, bounded, once the inventory read everything.
func (c *cli) resList(cmd *cobra.Command, a []string, disk, asJSON bool) error {
	ap, err := c.App()
	if err != nil {
		return err
	}
	ctx := cmd.Context()
	var only *model.Task
	if len(a) == 1 {
		if only, err = ap.Store.ResolveTask(ctx, a[0]); err != nil {
			return err
		}
	}
	inv, err := ap.CollectResources(ctx, disk)
	if err != nil && inv.ObjectsAt.IsZero() {
		return err // nothing read: not even the tasks
	}
	tasks, terr := ap.Store.ListTasks(ctx)
	if terr != nil {
		return terr
	}
	v := resView{inv: inv, slugs: map[int64]string{}}
	for _, t := range tasks {
		v.slugs[t.ID] = t.Slug
	}
	if only != nil {
		v.only = only.ID
	}
	var perr error
	if asJSON {
		perr = c.printJSON(v.json())
	} else {
		perr = v.writeTable(c.stdout, termWidth(c.stdout))
	}
	c.resProblems(inv, err)
	if perr != nil {
		return perr
	}
	if err == nil {
		sctx, cancel := context.WithTimeout(ctx, resSeedTimeout)
		defer cancel()
		_ = ap.SeedLedger(sctx) // best effort: the next inventory tries again
	}
	return nil
}

// resProblems prints on stderr what the inventory could not read: docker
// unreachable as an error, the rest as warnings. None fails the command.
func (c *cli) resProblems(inv resource.Inventory, err error) {
	if inv.Docker != nil {
		fmt.Fprintf(c.stderr, "atl: docker cannot be reached: %s\n", oneLine(inv.Docker.Error()))
	}
	seen := map[string]bool{}
	for _, e := range leafErrors(err) {
		if inv.Docker != nil && errors.Is(e, inv.Docker) {
			continue
		}
		if msg := oneLine(e.Error()); !seen[msg] {
			seen[msg] = true
			fmt.Fprintf(c.stderr, "atl: warning: %s\n", msg)
		}
	}
}

// leafErrors is err with every errors.Join in it opened up.
func leafErrors(err error) []error {
	if err == nil {
		return nil
	}
	j, ok := err.(interface{ Unwrap() []error })
	if !ok {
		return []error{err}
	}
	var out []error
	for _, e := range j.Unwrap() {
		out = append(out, leafErrors(e)...)
	}
	return out
}

// termWidth is the width of the terminal w is, 0 when w is no terminal:
// a table piped is not cut (as atl's other tables).
func termWidth(w io.Writer) int {
	f, ok := w.(*os.File)
	if !ok || !isTerminal(f) {
		return 0
	}
	if cols, _, err := term.GetSize(f.Fd()); err == nil && cols > 0 {
		return cols
	}
	return 80
}

func (c *cli) resLogsCmd() *cobra.Command {
	var follow bool
	var tail int
	cmd := &cobra.Command{
		Use:   "logs <ref> [-f] [--tail N]",
		Short: "Show the logs of a task's container (docker logs)",
		Long: "Show the logs of a container of this workspace's tasks: a task container, or one a task\n" +
			"created. <ref> is a full or 12+ character ID or a name; only containers atl res ls lists\n" +
			"are found. -f keeps printing what it logs, until ctrl-c.",
		Args: args(cobra.ExactArgs(1)),
		RunE: func(cmd *cobra.Command, a []string) error {
			if tail < 0 {
				return usagef("--tail takes 0 or more lines")
			}
			ap, err := c.App()
			if err != nil {
				return err
			}
			argv, err := ap.ResourceLogs(cmd.Context(), a[0], follow, tail)
			if err != nil {
				return err
			}
			return c.runDocker(argv)
		},
	}
	cmd.Flags().BoolVarP(&follow, "follow", "f", false, "keep printing what it logs")
	cmd.Flags().IntVar(&tail, "tail", app.DefaultLogTail, "show this many of the last lines")
	return cmd
}

func (c *cli) resShellCmd() *cobra.Command {
	var root bool
	cmd := &cobra.Command{
		Use:   "shell <ref> [--root]",
		Short: "Open a shell in a task's running container (bash if it has it, else sh)",
		Long: "Open an interactive shell in a running container of this workspace's tasks: in the task\n" +
			"container as your user, in the task dir, as its sessions run; in one a task created, as its\n" +
			"image's user. --root opens it as root. <ref> is a full or 12+ character ID or a name; only\n" +
			"containers atl res ls lists are found. It needs a terminal.",
		Args: args(cobra.ExactArgs(1)),
		RunE: func(cmd *cobra.Command, a []string) error {
			if !isTerminal(cmd.InOrStdin()) {
				return errors.New("atl res shell needs a terminal: stdin is not one")
			}
			ap, err := c.App()
			if err != nil {
				return err
			}
			argv, err := ap.ResourceShell(cmd.Context(), a[0], root)
			if err != nil {
				return err
			}
			return c.runDocker(argv)
		},
	}
	cmd.Flags().BoolVar(&root, "root", false, "as root (docker exec -u 0)")
	return cmd
}

// runDocker runs the docker command line argv on the terminal. Its exit
// status is atl's; docker has said why it failed.
func (c *cli) runDocker(argv []string) error {
	err := c.runOnTerminal(exec.Command(argv[0], argv[1:]...))
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		code := ee.ExitCode()
		if code <= 0 {
			code = exitErr
		}
		return exitCodeError{code}
	}
	return err
}

// resView is an inventory as atl res ls prints it: every task's, or only
// task only's (with the shared images it runs).
type resView struct {
	inv  resource.Inventory
	only int64 // 0: every task
	// slugs are the slugs of every task of the workspace, by ID: a ledger
	// row may name one the inventory does not list (a closed task with
	// nothing left on Docker).
	slugs map[int64]string
}

// tasks are the tasks the view lists.
func (v resView) tasks() []resource.TaskResources {
	if v.only == 0 {
		return v.inv.Tasks
	}
	for _, tr := range v.inv.Tasks {
		if tr.Task.ID == v.only {
			return []resource.TaskResources{tr}
		}
	}
	return nil
}

// shared are the shared images the view lists: with only, those its
// containers run.
func (v resView) shared() []resource.Object {
	if v.only == 0 {
		return v.inv.Shared
	}
	run := map[string]bool{}
	for _, tr := range v.tasks() {
		for _, o := range tr.Objects {
			if o.Kind == resource.KindContainer {
				run[o.ImageID] = true
			}
		}
	}
	var out []resource.Object
	for _, o := range v.inv.Shared {
		if run[o.ID] {
			out = append(out, o)
		}
	}
	return out
}

// sampled reports whether every running container of the workspace has
// stats: else its CPU and memory total is unknown, as it is without Docker
// (which containers run is unknown then).
func (v resView) sampled() bool {
	if v.inv.Docker != nil {
		return false
	}
	for _, tr := range v.inv.Tasks {
		if !sampled(tr.Objects) {
			return false
		}
	}
	return true
}

// The columns of atl res ls's table, those of the TUI's monitor view.
const (
	colName = iota
	colStatus
	colState
	colCPU
	colMem
	colSize
	resCols
)

var (
	resHeader = [resCols]string{"TASK", "STATUS", "STATE", "CPU", "MEM", "SIZE"}
	resRight  = [resCols]bool{colCPU: true, colMem: true, colSize: true}
)

// resFit are the steps that fit the table into a narrow terminal, in
// order, each taken only while the table is still too wide: a column cut
// down to min (its cells then end in …), or left out (min < 0).
var resFit = []struct{ col, min int }{
	{colName, 32},
	{colState, 16},
	{colName, 20},
	{colCPU, -1},
	{colState, 9},
	{colName, 16},
	{colState, -1},
	{colMem, -1},
	{colStatus, 5},
	{colName, 8},
	{colStatus, -1},
	{colName, 1},
}

// resRow is a line of the table: cells, or a group's title.
type resRow struct {
	title string
	cells [resCols]string
}

// writeTable prints the view as a table: the TOTAL line (not with only),
// then a row per task, its objects under it, then the shared images. With
// width > 0 no line is wider: names are cut with … and columns left out
// (resFit); with 0 nothing is cut.
func (v resView) writeTable(w io.Writer, width int) error {
	var lines []string
	if v.only == 0 {
		lines = append(lines, totalLines(v.inv.Total, v.sampled(), width)...)
		lines = append(lines, "")
	}
	rows := v.rows()
	widths, shown := fitColumns(rows, width)
	lines = append(lines, tableLine(resHeader, widths, shown, width))
	for _, r := range rows {
		if r.title != "" {
			lines = append(lines, cut(r.title, width))
			continue
		}
		lines = append(lines, tableLine(r.cells, widths, shown, width))
	}
	_, err := io.WriteString(w, strings.Join(lines, "\n")+"\n")
	return err
}

// rows are the table's rows: each task with its objects, by group, then
// the shared images.
func (v resView) rows() []resRow {
	also := map[string][]string{} // image ID → the slugs of the tasks that have it
	for _, tr := range v.inv.Tasks {
		for _, o := range tr.Objects {
			if o.Kind == resource.KindImage {
				also[o.ID] = append(also[o.ID], tr.Task.Slug)
			}
		}
	}
	var rows []resRow
	group := resource.GroupTask
	for _, tr := range v.tasks() {
		if tr.Group != group {
			group = tr.Group
			rows = append(rows, resRow{title: "Finished"})
		}
		rows = append(rows, resRow{cells: taskCells(tr)})
		for _, o := range tr.Objects {
			rows = append(rows, resRow{cells: objectCells(o, tr.Task, also[o.ID])})
		}
	}
	if shared := v.shared(); len(shared) > 0 {
		rows = append(rows, resRow{title: "Shared"})
		for _, o := range shared {
			rows = append(rows, resRow{cells: objectCells(o, resource.Task{}, nil)})
		}
	}
	return rows
}

// taskCells is a task's row: its totals.
func taskCells(tr resource.TaskResources) [resCols]string {
	s := tr.Summary
	var c [resCols]string
	c[colName] = oneLine(tr.Task.Slug)
	c[colStatus] = string(tr.Task.Status)
	switch {
	case tr.Rest == resource.RestSuspended && s.Freeable > 0:
		c[colState] = "suspended · " + resource.Bytes(s.Freeable) + " freeable"
	case tr.Rest != resource.RestNone:
		c[colState] = string(tr.Rest)
	case s.Running > 0:
		c[colState] = "running"
	case s.Containers > 0:
		c[colState] = "stopped"
	}
	if s.Running > 0 {
		c[colCPU], c[colMem] = "?", "?"
		if sampled(tr.Objects) {
			c[colCPU], c[colMem] = percent(s.CPU), resource.Bytes(s.Mem)
		}
	}
	c[colSize] = sumSize(tr.Objects)
	return c
}

// sampled reports whether every running container of objs has stats.
func sampled(objs []resource.Object) bool {
	for _, o := range objs {
		if o.Kind == resource.KindContainer && o.State == "running" && o.Stats == nil {
			return false
		}
	}
	return true
}

// sumSize is what objs take on disk: "?" when a size is unknown, with ≥
// when one is a lower bound, "" when none has a size.
func sumSize(objs []resource.Object) string {
	var n int64
	sized, partial := false, false
	for _, o := range objs {
		if o.Kind == resource.KindNetwork {
			continue
		}
		if o.Size < 0 {
			return "?"
		}
		n += o.Size
		sized = true
		partial = partial || o.Partial
	}
	switch {
	case !sized:
		return ""
	case partial:
		return "≥" + resource.Bytes(n)
	}
	return resource.Bytes(n)
}

// objectCells is the row of object o of task t (the zero Task: a shared
// image); also are the slugs of the tasks that have o, when an image.
func objectCells(o resource.Object, t resource.Task, also []string) [resCols]string {
	var c [resCols]string
	c[colName] = "  " + oneLine(o.Name)
	c[colStatus] = string(o.Kind)
	switch o.Kind {
	case resource.KindContainer:
		if o.Agent {
			c[colStatus] = "task ctr"
		}
		c[colState] = oneLine(o.State)
		switch {
		case o.Stats != nil:
			c[colCPU], c[colMem] = percent(o.Stats.CPU), resource.Bytes(o.Stats.Mem)
		case o.State == "running":
			c[colCPU], c[colMem] = "?", "?"
		}
	case resource.KindVolume:
		if o.Anonymous {
			c[colState] = "anonymous"
		}
	case resource.KindImage:
		if t.ID != 0 {
			c[colState] = imageState(o, t, also)
		}
	}
	if o.Kind != resource.KindNetwork {
		c[colSize] = resource.Bytes(o.Size)
		if o.Partial && o.Size >= 0 {
			c[colSize] = "≥" + c[colSize]
		}
	}
	return c
}

// imageState is how task t has image o: built, pulled or used (by the
// ledger; one of its containers runs it), and which other tasks have it.
func imageState(o resource.Object, t resource.Task, also []string) string {
	how := "used"
	if o.Built {
		how = "built"
	} else {
		for _, u := range o.Uses {
			if u.TaskID == t.ID && u.Kind == sandbox.LedgerPulled {
				how = "pulled"
			}
		}
	}
	var others []string
	for _, s := range also {
		if s != t.Slug {
			others = append(others, s)
		}
	}
	if len(others) > 0 {
		how += " · also " + strings.Join(others, ", ")
	}
	return how
}

// percent is a CPU share: "0.4%", "12%".
func percent(v float64) string {
	if v < 9.95 {
		return strconv.FormatFloat(v, 'f', 1, 64) + "%"
	}
	return strconv.FormatFloat(v, 'f', 0, 64) + "%"
}

// plural is n and noun, plural unless n is 1.
func plural(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return strconv.Itoa(n) + " " + noun + "s"
}

// totalLines is the TOTAL line, as the monitor view's TOTAL row: on one
// line when it fits width (0: any), else broken between its parts. CPU
// and memory are ? unless sampled (every running container has stats).
func totalLines(t resource.Total, sampled bool, width int) []string {
	cpu := "CPU " + percent(t.CPU) // of one CPU, as docker stats, when the host's are unknown
	if t.NCPU > 0 {
		cpu = "CPU " + percent(t.CPU/float64(t.NCPU)) + " of " + strconv.Itoa(t.NCPU)
	}
	mem := "MEM " + resource.Bytes(t.Mem)
	if !sampled {
		cpu, mem = "CPU ?", "MEM ?"
		if t.NCPU > 0 {
			cpu += " of " + strconv.Itoa(t.NCPU)
		}
	}
	if t.MemTotal > 0 {
		mem += " of " + resource.Bytes(t.MemTotal)
	}
	disk := "DISK " + resource.Bytes(t.Disk)
	if t.Partial {
		disk = "DISK ≥" + resource.Bytes(t.Disk) + " ?"
	}
	parts := []string{
		plural(t.Tasks, "task"),
		fmt.Sprintf("%s (%d running)", plural(t.Containers, "container"), t.Running),
		cpu, mem, disk,
	}
	const lead, sep = "TOTAL  ", " · "
	var lines []string
	cur := lead + parts[0]
	for _, p := range parts[1:] {
		if width > 0 && ansi.StringWidth(cur+sep+p) > width {
			lines = append(lines, cut(cur, width))
			cur = strings.Repeat(" ", len(lead)) + p
			continue
		}
		cur += sep + p
	}
	return append(lines, cut(cur, width))
}

// fitColumns returns the width of each column and which are shown, so that
// the table's lines fit width (0: any): each column as wide as its widest
// cell, then the steps of resFit as long as needed.
func fitColumns(rows []resRow, width int) ([resCols]int, [resCols]bool) {
	var w [resCols]int
	var shown [resCols]bool
	for i, h := range resHeader {
		w[i], shown[i] = ansi.StringWidth(h), true
	}
	for _, r := range rows {
		if r.title != "" {
			continue
		}
		for i, s := range r.cells {
			w[i] = max(w[i], ansi.StringWidth(s))
		}
	}
	if width <= 0 {
		return w, shown
	}
	total := func() int {
		n, k := 0, 0
		for i := range w {
			if shown[i] {
				n, k = n+w[i], k+1
			}
		}
		return n + 2*(k-1)
	}
	for _, f := range resFit {
		over := total() - width
		if over <= 0 {
			break
		}
		if f.min < 0 {
			shown[f.col] = false
		} else if w[f.col] > f.min {
			w[f.col] = max(f.min, w[f.col]-over)
		}
	}
	return w, shown
}

// tableLine lays cells out in the shown columns, two spaces apart, cut to
// width (0: not cut).
func tableLine(cells [resCols]string, w [resCols]int, shown [resCols]bool, width int) string {
	var b strings.Builder
	for i, s := range cells {
		if !shown[i] {
			continue
		}
		if b.Len() > 0 {
			b.WriteString("  ")
		}
		s = cut(s, w[i])
		pad := strings.Repeat(" ", w[i]-ansi.StringWidth(s))
		if resRight[i] {
			b.WriteString(pad + s)
		} else {
			b.WriteString(s + pad)
		}
	}
	return cut(strings.TrimRight(b.String(), " "), width)
}

// cut is s cut to width columns, ending in … when cut; width 0 or less
// leaves it whole.
func cut(s string, width int) string {
	if width <= 0 || ansi.StringWidth(s) <= width {
		return s
	}
	return ansi.Truncate(s, width, "…")
}

// `atl res --json` prints one object (stable; times are RFC3339 UTC, null
// when never; sizes in bytes, null when unknown):
//
//	{"sandbox":true,"docker":{"reachable":true,"error":""},
//	 "measured":{"objects":"…","stats":"…","disk":null},
//	 "total":{"tasks":5,"containers":9,"running":4,"cpu_percent":302.4,"ncpu":8,
//	          "mem_bytes":…,"mem_total_bytes":…,"disk_bytes":…,"partial":true},
//	 "tasks":[{"slug":"…","status":"active","group":"task","rest":"",
//	           "summary":{"containers":3,"running":2,"cpu_percent":12.1,"mem_bytes":…,"volumes":2,
//	                      "volume_bytes":null,"images":2,"disk_bytes":null,"freeable_bytes":null},
//	           "objects":[…]}],
//	 "shared":[…]}
//
// An object has kind, id and name, then by kind: a container agent (the
// task container), state, image, image_id, created, size_bytes (its
// writable layer) and stats (null when not running); a volume anonymous
// and size_bytes; an image refs, built, uses (which tasks pulled or used
// it, as the ledger has it) and size_bytes; a worktree (id: its path)
// partial and size_bytes; a network nothing more. total is the whole
// workspace's, also with <task>, whose tasks and shared are that task's
// and the shared images its containers run. cpu_percent is docker stats'
// (percent of one CPU); cpu_percent and mem_bytes of total and of a
// summary are null when a running container they add up has no stats
// sample. disk_bytes in total is a lower bound when partial. A use names
// its task by slug and by task_id, any task of the workspace.
// tasks, shared, objects, refs and uses are never null.
type jsonRes struct {
	Sandbox  bool            `json:"sandbox"`
	Docker   jsonResDocker   `json:"docker"`
	Measured jsonResMeasured `json:"measured"`
	Total    jsonResTotal    `json:"total"`
	Tasks    []jsonResTask   `json:"tasks"`
	Shared   []any           `json:"shared"`
}

type jsonResDocker struct {
	Reachable bool   `json:"reachable"`
	Error     string `json:"error"`
}

type jsonResMeasured struct {
	Objects *string `json:"objects"`
	Stats   *string `json:"stats"`
	Disk    *string `json:"disk"`
}

type jsonResTotal struct {
	Tasks         int      `json:"tasks"`
	Containers    int      `json:"containers"`
	Running       int      `json:"running"`
	CPUPercent    *float64 `json:"cpu_percent"`
	NCPU          int      `json:"ncpu"`
	MemBytes      *int64   `json:"mem_bytes"`
	MemTotalBytes int64    `json:"mem_total_bytes"`
	DiskBytes     int64    `json:"disk_bytes"`
	Partial       bool     `json:"partial"`
}

type jsonResTask struct {
	Slug    string         `json:"slug"`
	Status  string         `json:"status"`
	Group   string         `json:"group"`
	Rest    string         `json:"rest"`
	Summary jsonResSummary `json:"summary"`
	Objects []any          `json:"objects"`
}

type jsonResSummary struct {
	Containers    int      `json:"containers"`
	Running       int      `json:"running"`
	CPUPercent    *float64 `json:"cpu_percent"`
	MemBytes      *int64   `json:"mem_bytes"`
	Volumes       int      `json:"volumes"`
	VolumeBytes   *int64   `json:"volume_bytes"`
	Images        int      `json:"images"`
	DiskBytes     *int64   `json:"disk_bytes"`
	FreeableBytes *int64   `json:"freeable_bytes"`
}

type jsonResContainer struct {
	Kind      string        `json:"kind"`
	ID        string        `json:"id"`
	Name      string        `json:"name"`
	Agent     bool          `json:"agent"`
	State     string        `json:"state"`
	Image     string        `json:"image"`
	ImageID   string        `json:"image_id"`
	Created   *string       `json:"created"`
	SizeBytes *int64        `json:"size_bytes"`
	Stats     *jsonResStats `json:"stats"`
}

type jsonResStats struct {
	CPUPercent    float64 `json:"cpu_percent"`
	MemBytes      int64   `json:"mem_bytes"`
	MemLimitBytes int64   `json:"mem_limit_bytes"`
	PIDs          int     `json:"pids"`
}

type jsonResNetwork struct {
	Kind string `json:"kind"`
	ID   string `json:"id"`
	Name string `json:"name"`
}

type jsonResVolume struct {
	Kind      string `json:"kind"`
	ID        string `json:"id"`
	Name      string `json:"name"`
	Anonymous bool   `json:"anonymous"`
	SizeBytes *int64 `json:"size_bytes"`
}

type jsonResImage struct {
	Kind      string       `json:"kind"`
	ID        string       `json:"id"`
	Name      string       `json:"name"`
	Refs      []string     `json:"refs"`
	Built     bool         `json:"built"`
	Uses      []jsonResUse `json:"uses"`
	SizeBytes *int64       `json:"size_bytes"`
}

type jsonResUse struct {
	Task   string  `json:"task"`
	TaskID int64   `json:"task_id"`
	Kind   string  `json:"kind"`
	At     *string `json:"at"`
	Seeded bool    `json:"seeded"`
}

type jsonResWorktree struct {
	Kind      string `json:"kind"`
	ID        string `json:"id"`
	Name      string `json:"name"`
	Partial   bool   `json:"partial"`
	SizeBytes *int64 `json:"size_bytes"`
}

// json is the view as atl res --json prints it.
func (v resView) json() jsonRes {
	inv := v.inv
	t := inv.Total
	out := jsonRes{
		Sandbox:  inv.Sandbox,
		Docker:   jsonResDocker{Reachable: inv.Docker == nil},
		Measured: jsonResMeasured{Objects: jsonTime(inv.ObjectsAt), Stats: jsonTime(inv.StatsAt), Disk: jsonTime(inv.DiskAt)},
		Total: jsonResTotal{Tasks: t.Tasks, Containers: t.Containers, Running: t.Running, NCPU: t.NCPU,
			MemTotalBytes: t.MemTotal, DiskBytes: t.Disk, Partial: t.Partial},
		Tasks:  []jsonResTask{},
		Shared: []any{},
	}
	if v.sampled() {
		out.Total.CPUPercent, out.Total.MemBytes = &t.CPU, &t.Mem
	}
	if inv.Docker != nil {
		out.Docker.Error = inv.Docker.Error()
	}
	for _, tr := range v.tasks() {
		s := tr.Summary
		jt := jsonResTask{Slug: tr.Task.Slug, Status: string(tr.Task.Status), Group: string(tr.Group), Rest: string(tr.Rest),
			Summary: jsonResSummary{Containers: s.Containers, Running: s.Running,
				Volumes: s.Volumes, VolumeBytes: jsonSize(s.VolumeBytes), Images: s.Images, DiskBytes: jsonSize(s.Disk),
				FreeableBytes: jsonSize(s.Freeable)},
			Objects: []any{}}
		if inv.Docker == nil && sampled(tr.Objects) {
			jt.Summary.CPUPercent, jt.Summary.MemBytes = &s.CPU, &s.Mem
		}
		for _, o := range tr.Objects {
			jt.Objects = append(jt.Objects, jsonObject(o, v.slugs))
		}
		out.Tasks = append(out.Tasks, jt)
	}
	for _, o := range v.shared() {
		out.Shared = append(out.Shared, jsonObject(o, v.slugs))
	}
	return out
}

// jsonObject is object o in atl res --json; slugs names the tasks of its
// ledger rows.
func jsonObject(o resource.Object, slugs map[int64]string) any {
	switch o.Kind {
	case resource.KindContainer:
		c := jsonResContainer{Kind: string(o.Kind), ID: o.ID, Name: o.Name, Agent: o.Agent, State: o.State, Image: o.Image,
			ImageID: o.ImageID, Created: jsonTime(o.Created), SizeBytes: jsonSize(o.Size)}
		if s := o.Stats; s != nil {
			c.Stats = &jsonResStats{CPUPercent: s.CPU, MemBytes: s.Mem, MemLimitBytes: s.MemLimit, PIDs: s.PIDs}
		}
		return c
	case resource.KindVolume:
		return jsonResVolume{Kind: string(o.Kind), ID: o.ID, Name: o.Name, Anonymous: o.Anonymous, SizeBytes: jsonSize(o.Size)}
	case resource.KindImage:
		img := jsonResImage{Kind: string(o.Kind), ID: o.ID, Name: o.Name, Refs: append([]string{}, o.Refs...), Built: o.Built,
			Uses: []jsonResUse{}, SizeBytes: jsonSize(o.Size)}
		for _, u := range o.Uses {
			img.Uses = append(img.Uses, jsonResUse{Task: slugs[u.TaskID], TaskID: u.TaskID, Kind: u.Kind, At: jsonTime(u.At), Seeded: u.Seeded})
		}
		return img
	case resource.KindWorktree:
		return jsonResWorktree{Kind: string(o.Kind), ID: o.ID, Name: o.Name, Partial: o.Partial, SizeBytes: jsonSize(o.Size)}
	}
	return jsonResNetwork{Kind: string(o.Kind), ID: o.ID, Name: o.Name}
}

// jsonTime is t in RFC3339 UTC, nil (null) when zero.
func jsonTime(t time.Time) *string {
	if t.IsZero() {
		return nil
	}
	s := rfc3339(t)
	return &s
}

// jsonSize is size n, nil (null) when unknown (negative).
func jsonSize(n int64) *int64 {
	if n < 0 {
		return nil
	}
	return &n
}
