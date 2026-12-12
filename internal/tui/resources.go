package tui

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/andreujuanc/atelier/internal/app"
	"github.com/andreujuanc/atelier/internal/model"
	"github.com/andreujuanc/atelier/internal/resource"
)

// The resources of the workspace's tasks (docs/resources.md, "TUI"): a
// chain of object scans (the objects, and the CPU and memory of the
// running containers) while the TUI runs, and the Resources block of the
// task panel, which shows the last inventory. The panel never starts a
// scan, and nothing here ever measures the disk (resource.PartDisk): only
// the monitor view does, on demand (monitor.go).

const (
	// scanEvery is how long after a scan ended the next one starts;
	// scanEveryOpen while the monitor view is open.
	scanEvery     = 8 * time.Second
	scanEveryOpen = 4 * time.Second
	// scanStale is how old the objects shown may be before the panel says
	// how old they are (stale): a scan failed to read them, or runs slow.
	scanStale = 3 * scanEvery
)

// Messages of the scan chain.
type (
	// scanTickMsg starts the chain's next scan, unless a newer link has
	// replaced the one that armed it (seq).
	scanTickMsg struct{ seq int }
	// scanMsg ends a scan: the inventory as it is now, and what the scan
	// could not read.
	scanMsg struct {
		inv resource.Inventory
		err error
	}
)

// startScan scans the objects (Resources) from now: the scanner keeps its
// own time limits, per docker call.
func (m *Model) startScan() tea.Cmd {
	m.scanning, m.scanStart = true, m.now()
	be, ctx := m.be, m.ctx
	return func() tea.Msg {
		inv, err := be.Resources(ctx, resource.PartObjects)
		return scanMsg{inv: inv, err: err}
	}
}

// scanTicked starts the chain's next scan. Only a result arms a tick, so
// one scan runs at a time. While a program runs on the terminal (an
// attach, atl diff) Bubble Tea handles no message: no scan starts (one in
// flight runs to its end), and a tick that came due fires once the TUI is
// back.
func (m *Model) scanTicked(msg scanTickMsg) tea.Cmd {
	if msg.seq != m.scanSeq || m.scanning {
		return nil
	}
	return m.startScan()
}

// scanNow scans now, out of the chain's cadence (after a status change or
// a release), or as soon as the scan in flight ends. The tick armed is
// dropped: this scan's result arms the next one.
func (m *Model) scanNow() tea.Cmd {
	if m.scanning {
		m.rescan = true
		return nil
	}
	m.scanSeq++
	return m.startScan()
}

// scanned keeps the inventory a scan read, and arms the chain's next tick
// (or scans again at once when asked to meanwhile). An inventory older
// than the one shown (a scan that read nothing) is not kept. What the
// scan could not read is workspace-wide: it goes to the status line, each
// error once while it lasts (as the dirty check's), unless docker could
// not be reached (the panel says so) or another scan ran
// (resource.ErrBusy).
func (m *Model) scanned(msg scanMsg) tea.Cmd {
	m.scanning, m.lastStart, m.scanEnd = false, m.scanStart, m.now()
	if errors.Is(msg.err, errStopped) || m.ctx.Err() != nil {
		return nil // the TUI stops
	}
	if m.inv == nil || !msg.inv.ObjectsAt.Before(m.inv.ObjectsAt) {
		inv := msg.inv
		m.inv = &inv
	}
	if msg.err == nil || msg.inv.Docker != nil {
		m.invErr = ""
	} else if e := msg.err.Error(); !errors.Is(msg.err, resource.ErrBusy) && e != m.invErr {
		m.invErr = e
		if !strings.HasPrefix(e, "resources:") {
			e = "resources: " + e
		}
		m.setStatusErr(strings.TrimSpace(e), true)
	}
	m.scanSeq++
	if m.rescan {
		m.rescan = false
		return m.startScan()
	}
	every := scanEvery
	if m.res != nil {
		every = scanEveryOpen
	}
	return m.after(every, scanTickMsg{seq: m.scanSeq})
}

// objectsStale reports whether the objects inv shows are older than
// scanStale, and a scan should have read them since: the last scan that
// ended did not read them after it started (it could not), or the
// scan in flight has run for scanStale already. A scan running, or one
// that read them late (docker slow to answer), does not make them stale.
func (m *Model) objectsStale(inv *resource.Inventory, now time.Time) bool {
	if inv.ObjectsAt.IsZero() || now.Sub(inv.ObjectsAt) < scanStale {
		return false
	}
	return !inv.ObjectsAt.After(m.lastStart) || m.scanning && now.Sub(m.scanStart) >= scanStale
}

// release carries out the confirmed plan p (Release) in the background,
// the steps and warnings it tells shown in the task's panel as they come,
// as a status change's are (changeLines); opDone shows how it ended.
func (m *Model) release(p *app.ReleasePlan) tea.Cmd {
	id, slug, ctx, be, send := p.Task.ID, p.Task.Slug, m.ctx, m.be, m.sendOut
	op, done := releaseWords(p.Level)
	m.busy[id] = op + " " + slug
	m.changes[id] = &statusChange{level: p.Level}
	return m.afterOut(func() tea.Msg {
		out := &lineWriter{send: func(s string) { send(changeLineMsg{id: id, line: s}, s) }}
		msg := opMsg{id: id, slug: slug, op: "release", err: be.Release(ctx, p, out)}
		if msg.err == nil {
			msg.text = slug + " " + done
		}
		return msg
	})
}

// releaseWords name a release at level l: the operation in progress (the
// busy list), and what the task is once it ended.
func releaseWords(l app.ReleaseLevel) (op, done string) {
	switch l {
	case app.ReleaseRuntime:
		return "suspend", "suspended"
	case app.ReleaseContainers:
		return "free disk", "disk freed"
	}
	return "release", "released"
}

// releaseTexts are the heading of a release's steps at level l in the
// panel, what it says while it runs, and once it ended well.
func releaseTexts(l app.ReleaseLevel) (heading, running, done string) {
	switch l {
	case app.ReleaseRuntime:
		return "Suspend", "suspending…", "✓ suspended"
	case app.ReleaseContainers:
		return "Free disk", "freeing the disk…", "✓ disk freed"
	}
	return "Release", "releasing…", "✓ released"
}

// pruneHint is what a finished task's Resources line ends with: how to
// clean up what it left, the key of the monitor view (where P prunes).
const pruneHint = "M"

// resPart is a part of a task's Resources line: its text in full and in a
// compact form, and when it goes once the line runs out of room.
type resPart struct {
	long, short []seg
	// drop is the order the parts are dropped in, lowest first; 0: never
	// (the line is cut instead).
	drop int
	// sized: the part shows a size of the last disk pass; age: it is
	// those sizes' age, which goes with the last of them.
	sized, age bool
}

// The drop order of the parts: the least telling goes first.
const (
	dropImages = iota + 1
	dropNetworks
	dropVolumes
	dropDisk
	dropFreeable
	dropSizesAge
	dropMem
	dropCPU
	dropPrune
	dropContainers
	dropStale
)

// resourceLines is task's Resources block for the details pane at width
// w: a rule, then one line, two when it does not fit (fitParts), made from
// the last inventory only. Nothing before the first scan ended, nor when
// it has nothing to say of the task.
func (m *Model) resourceLines(task model.Task, w int) []string {
	parts, warnLine := m.resourceParts(task)
	if len(parts) == 0 || w <= 0 {
		return nil
	}
	return append([]string{rule("Resources", w)}, fitParts(parts, w, warnLine)...)
}

// resourceParts are the parts of task's Resources line, in their order
// (docs/resources.md, "Task panel"): the docker or rest marker, the
// containers with their CPU and memory, networks, volumes and images,
// the worktrees' disk, the age of the sizes; the age of the objects when
// they are stale (objectsStale); last, a finished task's hint to prune.
// What is not there, or was never measured, is left out; what the last
// scan could not read is the status line's (scanned). warnLine: the task
// is finished and left something on Docker, the line is a warning.
func (m *Model) resourceParts(task model.Task) (parts []resPart, warnLine bool) {
	inv := m.inv
	if inv == nil {
		return nil, false
	}
	plain := lipgloss.NewStyle()
	one := func(text string, st lipgloss.Style) []seg { return []seg{{text, st}} }
	labelled := func(label, value string) []seg { return []seg{{label + " ", labelStyle}, {value, plain}} }
	now := m.now()
	if inv.Docker != nil && inv.Sandbox {
		parts = append(parts, resPart{long: one("docker not reachable", warnStyle), short: one("no docker", warnStyle)})
	}
	var tr *resource.TaskResources
	for i := range inv.Tasks {
		if inv.Tasks[i].Task.ID == task.ID {
			tr = &inv.Tasks[i]
		}
	}
	if tr != nil {
		s := tr.Summary
		var networks, worktrees int
		stats, partial := true, false
		for _, o := range tr.Objects {
			switch o.Kind {
			case resource.KindNetwork:
				networks++
			case resource.KindWorktree:
				worktrees++
				partial = partial || o.Partial
			case resource.KindContainer:
				stats = stats && (o.State != "running" || o.Stats != nil)
			}
		}
		switch tr.Rest {
		case resource.RestSuspended:
			parts = append(parts, resPart{long: one("suspended", dimStyle), short: one("suspended", dimStyle)})
			if s.Freeable >= 0 {
				f := one(resource.Bytes(s.Freeable)+" freeable", dimStyle)
				parts = append(parts, resPart{long: f, short: f, drop: dropFreeable, sized: true})
			}
		case resource.RestFreed:
			parts = append(parts, resPart{long: one("freed", dimStyle), short: one("freed", dimStyle)})
		}
		if s.Containers > 0 {
			long, short := strconv.Itoa(s.Containers), strconv.Itoa(s.Containers)
			if s.Running > 0 {
				long += fmt.Sprintf(" (%d running)", s.Running)
				short += fmt.Sprintf(" (%d run)", s.Running)
			}
			parts = append(parts, resPart{long: labelled("containers", long), short: labelled("ctr", short), drop: dropContainers})
		}
		if s.Running > 0 && stats {
			cpu := labelled("cpu", fmt.Sprintf("%.0f%%", s.CPU))
			mem := labelled("mem", resource.Bytes(s.Mem))
			parts = append(parts, resPart{long: cpu, short: cpu, drop: dropCPU}, resPart{long: mem, short: mem, drop: dropMem})
		}
		if networks > 0 {
			n := strconv.Itoa(networks)
			parts = append(parts, resPart{long: labelled("networks", n), short: labelled("net", n), drop: dropNetworks})
		}
		if s.Volumes > 0 {
			n, sized := strconv.Itoa(s.Volumes), s.VolumeBytes >= 0
			if sized {
				n += " (" + resource.Bytes(s.VolumeBytes) + ")"
			}
			parts = append(parts, resPart{long: labelled("volumes", n), short: labelled("vol", n), drop: dropVolumes, sized: sized})
		}
		if s.Images > 0 {
			n := strconv.Itoa(s.Images)
			parts = append(parts, resPart{long: labelled("images", n), short: labelled("img", n), drop: dropImages})
		}
		if worktrees > 0 && s.Disk >= 0 {
			d := resource.Bytes(s.Disk)
			if partial {
				d = "≥" + d
			}
			parts = append(parts, resPart{long: labelled("disk", d), short: labelled("disk", d), drop: dropDisk, sized: true})
		}
		at := s.SizeAt
		if at.IsZero() {
			at = inv.DiskAt
		}
		if !at.IsZero() && slices.ContainsFunc(parts, func(p resPart) bool { return p.sized }) {
			age := humanAge(now.Sub(at))
			parts = append(parts, resPart{long: one("sizes "+age+" ago", dimStyle), short: one("sizes "+age, dimStyle), drop: dropSizesAge, age: true})
		}
	}
	if len(parts) > 0 && m.objectsStale(inv, now) {
		age := humanAge(now.Sub(inv.ObjectsAt))
		parts = append(parts, resPart{long: one("updated "+age+" ago", dimStyle), short: one(age+" ago", dimStyle), drop: dropStale})
	}
	if tr != nil && tr.Group == resource.GroupFinished {
		warnLine = true
		hint := one("prune: "+pruneHint, warnStyle)
		parts = append(parts, resPart{long: hint, short: hint, drop: dropPrune})
	}
	return parts, warnLine
}

// fitParts lays parts out at width w, each line led by a space and the
// parts separated by " · ": in full on one line when they fit, else on
// two; else in their compact forms, on one line or two. When even those
// do not fit, the parts are dropped in their drop order, lowest first (the
// age of the sizes with the last size), until the rest fit; what still
// does not is cut with "…". warnLine draws every part in the warning
// colour. No line is wider than w.
func fitParts(parts []resPart, w int, warnLine bool) []string {
	const maxLines = 2
	sep := dimStyle.Render(" · ")
	if warnLine {
		sep = warnStyle.Render(" · ")
	}
	drawn := make([]drawnPart, len(parts))
	for i, p := range parts {
		drawn[i] = drawPart(p, warnLine)
	}
	for {
		for _, form := range []int{0, 1} {
			if lines, ok := packParts(drawn, form, sep, w); ok && len(lines) <= maxLines {
				return lines
			}
		}
		i := -1
		for j, p := range drawn {
			if p.drop > 0 && (i < 0 || p.drop < drawn[i].drop) {
				i = j
			}
		}
		if i < 0 {
			break
		}
		drawn = slices.Delete(drawn, i, i+1)
		if !slices.ContainsFunc(drawn, func(p drawnPart) bool { return p.sized }) {
			drawn = slices.DeleteFunc(drawn, func(p drawnPart) bool { return p.age })
		}
	}
	// The parts that are never dropped, compact, cut to one line.
	texts := make([]string, len(drawn))
	for i, p := range drawn {
		texts[i] = p.text[1]
	}
	return []string{trunc(" "+strings.Join(texts, sep), w)}
}

// drawnPart is a resPart drawn: its full (0) and compact (1) forms, and
// their widths.
type drawnPart struct {
	text       [2]string
	width      [2]int
	drop       int
	sized, age bool
}

// drawPart draws p's two forms, every segment in the warning colour on a
// warning line.
func drawPart(p resPart, warnLine bool) drawnPart {
	d := drawnPart{drop: p.drop, sized: p.sized, age: p.age}
	for i, segs := range [2][]seg{p.long, p.short} {
		var b strings.Builder
		for _, s := range segs {
			st := s.st
			if warnLine {
				st = warnStyle
			}
			b.WriteString(st.Render(s.text))
			d.width[i] += ansi.StringWidth(s.text)
		}
		d.text[i] = b.String()
	}
	return d
}

// packParts puts parts, in their full (form 0) or compact (1) form, on as
// few lines of width w as they take, in order, sep between two on a line.
// ok is false when one of them is wider than a line on its own.
func packParts(parts []drawnPart, form int, sep string, w int) (lines []string, ok bool) {
	cur, used := "", 0
	for _, p := range parts {
		text, pw := p.text[form], p.width[form]
		if 1+pw > w {
			return nil, false
		}
		switch {
		case used == 0:
			cur, used = " "+text, 1+pw
		case used+3+pw <= w:
			cur, used = cur+sep+text, used+3+pw
		default:
			lines = append(lines, cur)
			cur, used = " "+text, 1+pw
		}
	}
	if used > 0 {
		lines = append(lines, cur)
	}
	return lines, true
}
