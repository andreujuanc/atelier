package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/andreujuanc/atelier/internal/harness"
	"github.com/andreujuanc/atelier/internal/image"
	"github.com/andreujuanc/atelier/internal/sandbox"
	"github.com/andreujuanc/atelier/internal/workspace"
)

// SetupState is how one item of SetupStatus stands.
type SetupState string

const (
	SetupOK      SetupState = "ok"
	SetupMissing SetupState = "missing"
	SetupWarn    SetupState = "warn"
)

// The IDs of SetupStatus's items.
const (
	SetupRepos   = "repos"        // the repos dir: set, and has git repos
	SetupSandbox = "sandbox"      // the sandbox mode (off: sessions run here)
	SetupDocker  = "docker"       // the Docker daemon answers
	SetupImage   = "image"        // the task image is built (and which agents it has)
	SetupAgents  = "agents"       // sandbox off: the agent CLIs on PATH
	SetupHarness = "harness"      // the workspace's harness, and whether it is installed
	SetupToken   = "claude-token" // Claude Code's token for task sessions
	SetupAgyAuth = "agy-auth"     // how Antigravity logs in
)

// SetupItem is one thing a new user needs (SetupStatus).
type SetupItem struct {
	ID   string
	Name string // short, for a column: "Task image"
	// State: SetupMissing on a required item keeps the setup from being
	// done; SetupWarn never does.
	State    SetupState
	Required bool
	Text     string // one line: what was found
	Fix      string // what fixes it on the command line ("" none)
	Key      string // the TUI key that fixes it ("" none)
}

// OK reports whether the item needs nothing.
func (i SetupItem) OK() bool { return i.State == SetupOK }

// SetupStatus is what a new user still has to set up, as SetupStatus
// found it.
type SetupStatus struct {
	Items []SetupItem
	// Sandbox: sessions run in task containers (the task image matters).
	Sandbox bool
	// Installed are the harnesses found where sessions run: in the task
	// image with the sandbox on (nil when it is not built or cannot be
	// told), on PATH with it off.
	Installed []harness.Name
	// Known: Installed could be told (the image is there and answered).
	Known bool
	// Image is the workspace's task image (WorkspaceImage; sandbox on);
	// SharedImage: it is the shared sandbox.DefaultImage (atl without a
	// workspace, or Legacy); Legacy: the workspace has no own image yet
	// and runs on the shared one (its first build moves it to OwnImage);
	// Managed: the workspace's harnesses are its [harnesses.*] tables
	// (App.ManagedImage); CustomImage: another one, on the daemon but atl
	// did not build it (atl image build does not rebuild it).
	Image       string
	SharedImage bool
	Legacy      bool
	Managed     bool
	CustomImage bool
	// ImageMissing: Docker answered and the task image is not on it (atl
	// image build makes it); false when that could not be told.
	ImageMissing bool
	// Enabled are the harnesses the workspace's [harnesses.*] tables
	// enable (App.EnabledHarnesses); nil none.
	Enabled []harness.Name
	// Atl is how the fixes start a command for this workspace: "atl -w
	// <name>", or "atl" when no workspace is active.
	Atl string
	// Preferred is the workspace's harness ("" none: ask, or the one
	// installed); PreferredFrom says where it comes from.
	Preferred     harness.Name
	PreferredFrom string
	// Claude and Antigravity: the harness is installed or preferred, so
	// what it needs (a token, a login) is checked.
	Claude, Antigravity bool
	// Done: no required item is missing.
	Done bool
}

// Item returns the item id, nil if there is none.
func (s SetupStatus) Item(id string) *SetupItem {
	for i := range s.Items {
		if s.Items[i].ID == id {
			return &s.Items[i]
		}
	}
	return nil
}

// Pending are the items that are not OK, in order.
func (s SetupStatus) Pending() []SetupItem {
	var out []SetupItem
	for _, it := range s.Items {
		if !it.OK() {
			out = append(out, it)
		}
	}
	return out
}

// BuildHarnesses are the agents to build the task image with when the
// user has not said: those it has (Installed), those the workspace
// enables (Enabled) and the preferred one, else Claude Code.
func (s SetupStatus) BuildHarnesses() []harness.Name {
	out := UnionAgents(s.Installed, s.Enabled)
	if s.Preferred != "" {
		out = UnionAgents(out, []harness.Name{s.Preferred})
	}
	if len(out) == 0 {
		out = []harness.Name{harness.Claude}
	}
	return out
}

// ImageName names the task image for a sentence: its tag, and for the
// shared one, the legacy one, the workspace's own or a [sandbox] image.
func (s SetupStatus) ImageName() string {
	switch {
	case s.Legacy:
		return "the shared task image " + s.Image + " (this workspace has no own image yet)"
	case s.SharedImage:
		return "the task image " + s.Image + " (shared: no workspace)"
	case s.Managed:
		return "the workspace's task image " + s.Image
	}
	return "the task image " + s.Image + " ([sandbox] image)"
}

// UnionAgents is the agents of a and b, each once, in harness.All's
// order.
func UnionAgents(a, b []harness.Name) []harness.Name {
	var out []harness.Name
	for _, h := range harness.All() {
		if slices.Contains(a, h.Name()) || slices.Contains(b, h.Name()) {
			out = append(out, h.Name())
		}
	}
	return out
}

// HarnessList joins names with commas, as `atl image build --agents`
// takes them.
func HarnessList(names []harness.Name) string {
	s := make([]string, len(names))
	for i, n := range names {
		s[i] = string(n)
	}
	return strings.Join(s, ",")
}

// harnessLabels joins the products of names: "Claude Code, Antigravity".
func harnessLabels(names []harness.Name) string {
	s := make([]string, len(names))
	for i, n := range names {
		s[i] = harness.Product(n)
	}
	return strings.Join(s, ", ")
}

// AtlCommand is how a fix starts an atl command for a's workspace: "atl
// -w <name>" (its directory when it is not under the workspaces root),
// "atl" without one.
func (a *App) AtlCommand() string {
	if a.Workspace == nil || a.Workspace.Workspace == nil {
		return "atl"
	}
	ws := a.Workspace.Workspace
	if root, err := workspace.Root(); err == nil && filepath.Dir(ws.Dir) == root {
		return "atl -w " + ws.Name
	}
	return "atl -w " + ws.Dir
}

// ImageInfo is what ImageAgents found of a task image.
type ImageInfo struct {
	Present bool           // on the Docker daemon
	Agents  []harness.Name // the agent CLIs in it, in harness.All's order
	// Custom: present, not sandbox.DefaultImage and not built by atl (no
	// image.TaskLayerLabel): atl image build does not replace it.
	Custom bool
}

// ImageAgents reports whether task image tag is on the Docker daemon,
// which agent CLIs it has (a probe container of it) and whether it is a
// custom image, under setupTimeout, for a workspace being made (the
// selector's n, atl workspace new): what building the shared image for
// that workspace must not drop. An error when Docker does not answer or
// the probe fails. Tests replace it.
var ImageAgents = func(ctx context.Context, tag string) (ImageInfo, error) { return imageInfo(ctx, nil, tag) }

// imageInfo is ImageAgents with docker run by run (nil: sandbox.Docker).
func imageInfo(ctx context.Context, run sandbox.Runner, tag string) (ImageInfo, error) {
	ctx, cancel := context.WithTimeout(ctx, setupTimeout)
	defer cancel()
	a := &App{Docker: run}
	var info ImageInfo
	id, err := a.imageID(ctx, tag)
	if sandbox.IsNoSuch(err) {
		return info, nil
	}
	if err != nil {
		return info, err
	}
	info.Present = true
	if v, ok := setupImages.Load(id); ok {
		c := v.(setupImageInfo)
		info.Agents, info.Custom = slices.Clone(c.harnesses), !c.atlBuilt && tag != sandbox.DefaultImage
		return info, nil
	}
	_, built, err := image.TaskLayerBuilt(ctx, a.docker(), id)
	if err != nil {
		return info, err
	}
	info.Custom = !built && tag != sandbox.DefaultImage
	out, err := a.docker()(ctx, imageHarnessProbeArgs(id, "")...)
	if err != nil {
		return info, errors.New("ask the image for its agent CLIs: " + cleanLine(err.Error()))
	}
	info.Agents = parseHarnessProbe(out)
	setupImages.Store(id, setupImageInfo{harnesses: slices.Clone(info.Agents), atlBuilt: built})
	return info, nil
}

// setupTimeout bounds the docker calls of SetupStatus (the daemon's
// version, the image's status): the TUI asks in the background, but a
// hung daemon must not leave it waiting for ever.
const setupTimeout = 10 * time.Second

// imageStatus is App.ImageStatus; tests replace it.
var imageStatus = (*App).ImageStatus

// SetupStatus says what a new user still has to set up for sessions to
// start: the repos dir, the Docker daemon and the task image (with the sandbox on) or
// the agent CLIs on PATH (off), the workspace's harness and whether it
// is installed, Claude Code's token (when Claude Code is installed or
// preferred) and Antigravity's login (when it is). Each item says how to
// fix it. It is cheap (a docker version and the image's status, under
// setupTimeout) and changes nothing. Inside a task container it is done
// with no items.
func (a *App) SetupStatus(ctx context.Context) SetupStatus {
	var s SetupStatus
	if sandbox.Inside() {
		s.Done = true
		return s
	}
	pref, prefWhat := a.preferredHarness()
	prefName, prefErr := harness.Name(""), error(nil)
	if strings.TrimSpace(pref) != "" {
		if h, err := harness.Get(pref); err != nil {
			prefErr = err
		} else {
			prefName = h.Name()
		}
	}
	s.Preferred = prefName
	s.PreferredFrom = "atelier.toml"
	if strings.HasPrefix(prefWhat, "$") {
		s.PreferredFrom = "$" + harness.EnvVar
	}
	s.Sandbox = a.Sandbox != nil
	s.Atl = a.AtlCommand()
	s.Managed = a.ManagedImage()
	s.Enabled, _ = a.EnabledHarnesses() // an unreadable atelier.toml stopped atl before
	s.Items = append(s.Items, a.setupReposItem())
	if s.Sandbox {
		a.setupSandboxed(ctx, &s)
	} else {
		a.setupHost(&s)
	}
	s.Items = append(s.Items, setupHarnessItem(s, pref, prefErr))
	s.Claude = s.Preferred == harness.Claude || slices.Contains(s.Installed, harness.Claude)
	s.Antigravity = s.Preferred == harness.Antigravity || slices.Contains(s.Installed, harness.Antigravity)
	if s.Sandbox && s.Claude {
		s.Items = append(s.Items, a.setupTokenItem(s.Preferred, s.Atl))
	}
	if s.Sandbox && s.Antigravity {
		s.Items = append(s.Items, a.setupAgyAuthItem(s))
	}
	s.Done = true
	for _, it := range s.Items {
		if it.Required && it.State == SetupMissing {
			s.Done = false
		}
	}
	return s
}

// setupReposItem is the repos dir item: set (it has no default), and a
// directory with git repos in it (workspace.CheckReposDir).
func (a *App) setupReposItem() SetupItem {
	item := SetupItem{ID: SetupRepos, Name: "Repos dir", Required: true, Key: "R",
		Fix: "set repos in atelier.toml (R in the TUI), or $" + workspace.ReposVar}
	switch _, err := workspace.CheckReposDir(a.Paths.Workspace, a.Paths.Repos); {
	case a.Paths.Repos == "":
		item.State, item.Text = SetupMissing, "not set: atl needs the directory that holds your git repos"
	case err != nil:
		item.State, item.Text = SetupMissing, shortLine(err.Error(), 160)
	default:
		item.State, item.Text = SetupOK, a.Paths.Repos
	}
	return item
}

// setupSandboxed adds the Docker and task image items, and what the image
// has, to s.
func (a *App) setupSandboxed(ctx context.Context, s *SetupStatus) {
	ctx, cancel := context.WithTimeout(ctx, setupTimeout)
	defer cancel()
	dctx, dcancel := context.WithTimeout(ctx, checkTimeout)
	ver, err := a.docker()(dctx, "version", "--format", "{{.Server.Version}}")
	dcancel()
	if err != nil {
		s.Items = append(s.Items,
			SetupItem{ID: SetupDocker, Name: "Docker", State: SetupMissing, Required: true,
				Text: "cannot reach the Docker daemon: " + shortLine(err.Error(), 100),
				Fix:  "start Docker and give your user access to it (the docker group), or set ATL_SANDBOX=off"},
			SetupItem{ID: SetupImage, Name: "Task image", State: SetupMissing, Required: true,
				Text: "not checked: Docker does not answer"})
		return
	}
	s.Items = append(s.Items, SetupItem{ID: SetupDocker, Name: "Docker", State: SetupOK, Required: true,
		Text: "daemon " + strings.TrimSpace(ver)})
	st, err := a.setupImage(ctx)
	tag := st.Tag
	if tag == "" {
		tag = a.BuildTag()
	}
	s.Image, s.SharedImage, s.Legacy = tag, tag == sandbox.DefaultImage, st.Legacy
	s.CustomImage = err == nil && st.Present && st.Err == "" && !st.AtlBuilt && !sandbox.AtlImage(tag)
	shown := tag
	switch {
	case s.Legacy:
		shown = tag + " (shared legacy image, rebuild to move to " + a.OwnImage() + ")"
	case s.SharedImage:
		shown = tag + " (shared)"
	}
	item := SetupItem{ID: SetupImage, Name: "Task image", Required: true, Key: "I"}
	switch {
	case err != nil:
		item.State, item.Text = SetupMissing, "cannot tell whether "+tag+" is built: "+shortLine(err.Error(), 100)
	case !st.Present && st.Err != "":
		item.State, item.Text = SetupMissing, tag+": "+shortLine(st.Err, 100)
	case !st.Present:
		s.ImageMissing = true
		item.State, item.Text = SetupMissing, shown+" is not built: task sessions run in containers made from it"
	case st.Err != "" && len(st.Harnesses) == 0:
		// Built, but its agents could not be told (the probe failed):
		// sessions will say if one is missing.
		item.State, item.Text = SetupWarn, tag+" is built, but its agents cannot be told: "+shortLine(st.Err, 80)
	default:
		s.Installed, s.Known = slices.Clone(st.Harnesses), true
		item.State = SetupOK
		if len(st.Harnesses) == 0 {
			item.State, item.Text = SetupMissing, tag+" has no agent CLI (neither claude nor agy)"
		} else {
			item.Text = shown + ": " + harnessLabels(st.Harnesses)
		}
		if missing := notIn(s.Enabled, st.Harnesses); s.Managed && !s.Legacy && len(missing) > 0 && item.State == SetupOK {
			item.State, item.Text = SetupWarn, item.Text+"; "+harnessLabels(missing)+" enabled, rebuild needed"
		}
		if s.Legacy && item.State == SetupOK {
			item.State = SetupWarn // works, but should move
		}
	}
	switch {
	case s.Managed:
		item.Fix = s.Atl + " image build"
		if s.Legacy {
			item.Fix += " (moves the workspace to " + a.OwnImage() + ", keeping the harnesses it has)"
		} else if item.State == SetupOK {
			item.Fix += " (rebuilds what [harnesses.*] enables; " + s.Atl + " harness add/rm changes that)"
		}
	default:
		item.Fix = s.Atl + " image build --agents " + HarnessList(s.BuildHarnesses())
		if item.State == SetupOK {
			item.Fix += " (to rebuild or change its agents)"
		}
	}
	if s.CustomImage {
		// Not atl's to rebuild: whoever built it adds an agent.
		item.Key = ""
		item.Text = "custom image " + tag + ": atl doesn't build it"
		if len(st.Harnesses) > 0 {
			item.Text += "; it has " + harnessLabels(st.Harnesses)
		}
		item.Fix = "rebuild " + tag + " the way it was built, or remove [sandbox] image to use atl's"
	}
	s.Items = append(s.Items, item)
}

// notIn are the names of a that are not in b.
func notIn(a, b []harness.Name) []harness.Name {
	var out []harness.Name
	for _, n := range a {
		if !slices.Contains(b, n) {
			out = append(out, n)
		}
	}
	return out
}

// setupImageInfo is what setupImages remembers of a task image.
type setupImageInfo struct {
	harnesses []harness.Name
	atlBuilt  bool
}

// setupImages remembers, by image ID, the agents ImageStatus found in a
// task image and whether atl built it (an ID names the same content for
// ever): SetupStatus, which the TUI asks every half minute, runs
// ImageStatus's probe container only for an image it has not seen.
var setupImages sync.Map // image ID → setupImageInfo

// setupImage is the task image's status: from setupImages when the image
// (one docker image inspect) is one already asked, not built when there
// is none, else ImageStatus.
func (a *App) setupImage(ctx context.Context) (ImageStatus, error) {
	tag, legacy, err := a.WorkspaceImage(ctx)
	if err != nil {
		return ImageStatus{Tag: tag}, err
	}
	id, err := a.imageID(ctx, tag)
	if sandbox.IsNoSuch(err) {
		return ImageStatus{Tag: tag}, nil
	}
	if err == nil {
		if v, ok := setupImages.Load(id); ok {
			info := v.(setupImageInfo)
			return ImageStatus{Tag: tag, Legacy: legacy, Present: true, ID: id, Harnesses: slices.Clone(info.harnesses), AtlBuilt: info.atlBuilt}, nil
		}
	}
	st, err := imageStatus(a, ctx)
	if err == nil && st.Present && st.Err == "" && st.ID != "" {
		setupImages.Store(st.ID, setupImageInfo{harnesses: slices.Clone(st.Harnesses), atlBuilt: st.AtlBuilt})
	}
	return st, err
}

// setupHost adds, with the sandbox off, the sandbox item and the agent
// CLIs found on PATH to s.
func (a *App) setupHost(s *SetupStatus) {
	s.Items = append(s.Items, SetupItem{ID: SetupSandbox, Name: "Sandbox", State: SetupOK,
		Text: "off ($ATL_SANDBOX=off): sessions run on this machine, with your own logins"})
	for _, h := range harness.All() {
		if _, err := a.lookPath(h.Binary()); err == nil {
			s.Installed = append(s.Installed, h.Name())
		}
	}
	s.Known = true
	item := SetupItem{ID: SetupAgents, Name: "Agent CLIs", Required: true}
	if len(s.Installed) == 0 {
		item.State, item.Text = SetupMissing, "neither claude nor agy is on PATH"
		item.Fix = "install Claude Code (claude) or the Antigravity CLI (agy) and log in, or turn the sandbox on (unset ATL_SANDBOX)"
	} else {
		labels := make([]string, len(s.Installed))
		for i, n := range s.Installed {
			labels[i] = harness.Label(n)
		}
		item.State, item.Text = SetupOK, "on PATH: "+strings.Join(labels, ", ")
	}
	s.Items = append(s.Items, item)
}

// setupHarnessItem is the workspace harness item of s: pref (the raw
// preference) and prefErr (why it is not a harness).
func setupHarnessItem(s SetupStatus, pref string, prefErr error) SetupItem {
	item := SetupItem{ID: SetupHarness, Name: "Default agent", Key: "H"}
	item.Fix = "set harness = \"claude\" or \"antigravity\" in atelier.toml (H in the TUI), or remove it to be asked"
	where := "the task image"
	if !s.Sandbox {
		where = "PATH"
	}
	switch {
	case prefErr != nil:
		item.State, item.Required = SetupMissing, true
		item.Text = shortLine(pref, 30) + " (" + s.PreferredFrom + ") is not an agent: claude or antigravity"
	case s.Preferred != "" && s.Known && !slices.Contains(s.Installed, s.Preferred):
		item.State, item.Required = SetupMissing, true
		item.Text = harness.Product(s.Preferred) + " (" + s.PreferredFrom + "), but " + where + " does not have it"
		if s.Sandbox {
			item.Key = "I"
			item.Fix = s.Atl + " image build --agents " + HarnessList(s.BuildHarnesses()) + ", or change the default (H)"
			if s.Managed {
				item.Fix = s.Atl + " harness add " + string(s.Preferred) + ", or change the default (H)"
			}
			if s.CustomImage {
				item.Key = "H"
				item.Fix = "add it to the custom image " + s.Image + ", or change the default (H)"
			}
		}
	case s.Preferred != "":
		item.State = SetupOK
		item.Text = harness.Product(s.Preferred) + " (" + s.PreferredFrom + ")"
	case len(s.Installed) > 1:
		item.State = SetupOK
		item.Text = "none: each new session asks (" + harnessLabels(s.Installed) + " installed)"
	case len(s.Installed) == 1:
		item.State = SetupOK
		item.Text = "none: sessions run the one installed, " + harness.Product(s.Installed[0])
	default:
		item.State = SetupOK
		item.Text = "none: sessions run the agent installed (asking when both are)"
	}
	if s.PreferredFrom == "$"+harness.EnvVar && pref != "" {
		// The user's variable wins over atelier.toml (and H's write).
		item.Fix = "change or unset $" + harness.EnvVar + " in your environment (it overrides harness in atelier.toml)"
		if item.Key == "I" {
			add := s.Atl + " image build --agents " + HarnessList(s.BuildHarnesses())
			if s.Managed {
				add = s.Atl + " harness add " + string(s.Preferred)
			}
			item.Fix = add + ", or " + item.Fix
		}
	}
	return item
}

// setupTokenItem is the Claude Code token item: required unless the
// workspace prefers another harness (then only Claude Code sessions, the
// assistant and atl learn need it).
func (a *App) setupTokenItem(preferred harness.Name, atl string) SetupItem {
	item := SetupItem{ID: SetupToken, Name: "Claude token", Required: preferred == "" || preferred == harness.Claude,
		Fix: atl + " harness login claude", Key: "T"}
	need := "Claude Code sessions need it"
	if !item.Required {
		need = "only Claude Code sessions, the assistant and atl learn need it"
	}
	auth, err := a.claudeAuth()
	switch {
	case errors.Is(err, errNoClaudeAuth):
		item.State, item.Text = SetupMissing, "not set: "+need
		if !item.Required {
			item.State = SetupWarn
		}
		return item
	case err != nil:
		item.State, item.Text = SetupMissing, shortLine(err.Error(), 120)
		return item
	}
	if !auth.stored {
		var names []string
		for _, k := range claudeAuthVars {
			if _, ok := auth.vars[k]; ok {
				names = append(names, "$"+k)
			}
		}
		item.State, item.Text = SetupOK, "from the environment: "+strings.Join(names, ", ")
		return item
	}
	on := auth.storedAt.Local().Format(time.DateOnly)
	age := max(a.now().Sub(auth.storedAt), 0)
	switch {
	case age >= tokenLifetime:
		item.State, item.Text = SetupMissing, "the token stored on "+on+" has expired (they last a year)"
	case age >= tokenLifetime-tokenWarnBefore:
		item.State, item.Text = SetupWarn, "the token stored on "+on+" expires by "+
			auth.storedAt.Add(tokenLifetime).Local().Format(time.DateOnly)
	default:
		item.State, item.Text = SetupOK, "stored by atl token on "+on
	}
	return item
}

// setupAgyAuthItem says how Antigravity sessions log in: a key in the
// environment, or the login `atl harness login antigravity` stored. Without
// either it is missing (agy would ask for a Google login in each task's
// window): required when the workspace prefers Antigravity, or prefers
// none and Claude Code is not installed (s.Claude), else a warning.
func (a *App) setupAgyAuthItem(s SetupStatus) SetupItem {
	item := SetupItem{ID: SetupAgyAuth, Name: "Antigravity login",
		Required: s.Preferred == harness.Antigravity || (s.Preferred == "" && !s.Claude)}
	switch {
	case os.Getenv("GEMINI_API_KEY") != "":
		item.State, item.Text = SetupOK, "$GEMINI_API_KEY set (passed to Antigravity sessions by name)"
	case os.Getenv("AGY_ADC_AUTH") != "":
		item.State, item.Text = SetupOK, "$AGY_ADC_AUTH set (Application Default Credentials; atl doctor checks them)"
	case a.agyAuthToken() != "":
		item.State, item.Text = SetupOK, "stored by atl token (mounted read-only into task containers)"
		if fi, err := os.Stat(a.Paths.AgyAuthToken()); err == nil {
			item.Text = "stored by atl token on " + fi.ModTime().Local().Format(time.DateOnly) + " (mounted read-only into task containers)"
		}
	default:
		item.State, item.Text = SetupMissing, "not logged in — press T"
		if !item.Required {
			item.State = SetupWarn
		}
		item.Fix, item.Key = s.Atl+" harness login antigravity", "T"
	}
	return item
}

// shortLine is s on one line (control characters and runs of blanks as
// one space), cut to n runes.
func shortLine(s string, n int) string {
	s = strings.Join(strings.Fields(cleanLine(s)), " ")
	if r := []rune(s); len(r) > n {
		return string(r[:n-1]) + "…"
	}
	return s
}
