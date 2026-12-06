package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/andreujuanc/atelier/internal/harness"
	"github.com/andreujuanc/atelier/internal/model"
	"github.com/andreujuanc/atelier/internal/sandbox"
	"github.com/andreujuanc/atelier/internal/workspace"
)

// What `atl harness` shows and changes: each harness's status in the
// workspace (docs/harness.md), and the [harnesses.*] tables and default
// it edits. The CLI strings the steps of add and rm together.

// HarnessState is how a harness stands in the workspace: the same states
// on every surface.
type HarnessState string

const (
	HarnessReady         HarnessState = "ready"
	HarnessNotInstalled  HarnessState = "not installed"
	HarnessNotLoggedIn   HarnessState = "not logged in"
	HarnessRebuildNeeded HarnessState = "enabled, rebuild needed"
	HarnessNotEnabled    HarnessState = "in image, not enabled"
	HarnessLegacy        HarnessState = "shared legacy image, rebuild to move"
)

// harnessState is the state of a harness: enabled ([harnesses.<name>]),
// installed (in the image sessions use), loggedIn; legacy: the workspace
// runs on the shared image it has not moved from; managed: its harnesses
// are its tables (App.ManagedImage; not a custom image, nor the shared
// one without a workspace, whose tables mean nothing).
func harnessState(enabled, installed, loggedIn, legacy, managed bool) HarnessState {
	switch {
	case !installed && enabled && managed:
		return HarnessRebuildNeeded
	case !installed:
		return HarnessNotInstalled
	case legacy:
		return HarnessLegacy
	case managed && !enabled:
		return HarnessNotEnabled
	case !loggedIn:
		return HarnessNotLoggedIn
	}
	return HarnessReady
}

// HarnessInfo is one harness of a HarnessReport.
type HarnessInfo struct {
	Name      harness.Name `json:"name"`
	State     HarnessState `json:"state"`
	Enabled   bool         `json:"enabled"`   // a [harnesses.<name>] table
	Installed bool         `json:"installed"` // in the image (with the sandbox off: on PATH)
	// Version is the first line its Harness.VersionArgv prints in the image
	// ("" not installed, not asked, or no answer).
	Version  string `json:"version,omitempty"`
	LoggedIn bool   `json:"logged_in"`
	// Login says how it logs in ("stored token (2026-01-02)",
	// "$GEMINI_API_KEY"), or why not; "" none.
	Login string `json:"login"`
	// Warning is what may still keep it from logging in although it
	// counts as logged in (a stored Claude Code token over a year old);
	// "" none.
	Warning string `json:"warning,omitempty"`
	Default bool   `json:"default"`
}

// HarnessReport is `atl harness ls`: every harness's status in the
// workspace.
type HarnessReport struct {
	Sandbox bool `json:"sandbox"` // off: sessions run the harnesses on PATH
	// Image is the image sessions run in (WorkspaceImage); Present: it is
	// on the Docker daemon. Legacy: the workspace runs on the shared image
	// until its first build moves it to Own. Custom: a [sandbox] image
	// (user-managed: atl harness add/rm refuse). Managed: App.ManagedImage.
	Image   string `json:"image,omitempty"`
	Present bool   `json:"present"`
	Legacy  bool   `json:"legacy,omitempty"`
	Own     string `json:"own,omitempty"`
	Custom  bool   `json:"custom,omitempty"`
	Managed bool   `json:"managed"`
	// Default is the default harness ("" none), DefaultFrom where it is
	// set: atelier.toml, or $ATL_HARNESS in the user's environment (which
	// overrides atelier.toml).
	Default     harness.Name  `json:"default,omitempty"`
	DefaultFrom string        `json:"default_from,omitempty"`
	Harnesses   []HarnessInfo `json:"harnesses"`
	// Stale are the open tasks whose container is on an older image than
	// their image name has (StaleTasks): `atl restart --stale`.
	Stale []string `json:"stale,omitempty"`
	// Err says what could not be found out; "" nothing.
	Err string `json:"error,omitempty"`
}

// Info returns the row of harness n.
func (r HarnessReport) Info(n harness.Name) HarnessInfo {
	for _, h := range r.Harnesses {
		if h.Name == n {
			return h
		}
	}
	return HarnessInfo{Name: n}
}

// HarnessReport reports every harness's status in the workspace: whether
// [harnesses.*] enables it, whether the image sessions use has it (one
// probe container of it; with the sandbox off, PATH), its version there
// (versions: one more container per harness installed), its login, the
// default, and the open tasks on an older image (when the database is
// open). What docker cannot tell is in Err; the error is ctx's, or an
// unreadable atelier.toml.
func (a *App) HarnessReport(ctx context.Context, versions bool) (HarnessReport, error) {
	r := HarnessReport{Sandbox: a.Sandbox != nil, Managed: a.Sandbox != nil && a.ManagedImage(), Custom: a.CustomImage() != ""}
	enabled, err := a.EnabledHarnesses()
	if err != nil {
		return r, err
	}
	pref, prefWhat := a.preferredHarness()
	if h, err := harness.Get(pref); err == nil {
		r.Default, r.DefaultFrom = h.Name(), workspace.File
		if strings.HasPrefix(prefWhat, "$") {
			r.DefaultFrom = "$" + harness.EnvVar
		}
	}
	var installed []harness.Name
	id := ""
	if r.Sandbox {
		if _, err := a.checkDocker(ctx); err != nil {
			r.Err = err.Error()
		} else if r.Image, r.Legacy, err = a.WorkspaceImage(ctx); err != nil {
			r.Err = err.Error()
		} else {
			if r.Legacy {
				r.Own = a.OwnImage()
			}
			id, err = a.imageID(ctx, r.Image)
			switch {
			case sandbox.IsNoSuch(err):
				id = ""
			case err != nil:
				r.Err = cleanLine(err.Error())
				id = ""
			default:
				r.Present = true
				info, err := imageInfo(ctx, a.docker(), id)
				if err != nil {
					r.Err = cleanLine(err.Error())
				}
				installed = info.Agents
			}
		}
	} else {
		for _, h := range harness.All() {
			if _, err := a.lookPath(h.Binary()); err == nil {
				installed = append(installed, h.Name())
			}
		}
	}
	for _, h := range harness.All() {
		n := h.Name()
		i := HarnessInfo{Name: n, Enabled: slices.Contains(enabled, n), Installed: slices.Contains(installed, n), Default: n == r.Default}
		i.Login, i.LoggedIn = a.HarnessLogin(n)
		if n == harness.Claude && a.Sandbox != nil {
			i.Warning = a.claudeTokenWarning()
		}
		i.State = harnessState(i.Enabled, i.Installed, i.LoggedIn, r.Legacy, r.Managed)
		r.Harnesses = append(r.Harnesses, i)
	}
	if versions && id != "" {
		// One probe container per harness installed, at once.
		var wg sync.WaitGroup
		for k, h := range harness.All() {
			if r.Harnesses[k].Installed {
				wg.Add(1)
				go func() {
					defer wg.Done()
					r.Harnesses[k].Version = a.harnessVersion(ctx, id, h)
				}()
			}
		}
		wg.Wait()
	}
	if r.Sandbox && a.Store != nil && r.Err == "" {
		stale, err := a.StaleTasks(ctx)
		for _, t := range stale {
			r.Stale = append(r.Stale, t.Slug)
		}
		if err != nil {
			r.Err = cleanLine(err.Error())
		}
	}
	return r, ctx.Err()
}

// HarnessLogin says how harness n logs in for sandboxed sessions, and
// whether it does: a login variable (Harness.LoginEnv) set where atl
// runs, else what `atl harness login` stored. With the sandbox off,
// sessions use the user's own login. A login variable in atelier.toml
// would not count: atl never takes secrets from there.
func (a *App) HarnessLogin(n harness.Name) (string, bool) {
	if a.Sandbox == nil {
		return "your own (sandbox off)", true
	}
	for _, k := range harness.MustGet(n).LoginEnv() {
		if os.Getenv(k) != "" {
			return "$" + k, true
		}
	}
	switch n {
	case harness.Claude:
		st, ok, err := a.loadToken()
		switch {
		case err != nil:
			return "stored token unreadable", false
		case !ok:
			return "", false
		case a.now().Sub(st.StoredAt) >= tokenLifetime:
			// Over a year old: probably expired, but only Anthropic knows,
			// so a warning (HarnessInfo.Warning, sandboxAuth), not a block.
			return "stored token (" + st.StoredAt.Local().Format(time.DateOnly) + ", expired?)", true
		}
		return "stored token (" + st.StoredAt.Local().Format(time.DateOnly) + ")", true
	case harness.Antigravity:
		if tok := a.agyAuthToken(); tok != "" {
			if fi, err := os.Stat(tok); err == nil {
				return "stored login (" + fi.ModTime().Local().Format(time.DateOnly) + ")", true
			}
			return "stored login", true
		}
	}
	return "", false
}

// harnessLoginErr is nil when harness n is logged in for new sessions
// (HarnessLogin), else why not and how to log in: what keeps it from
// being ready (docs/harness.md). Claude Code with no login at all says
// what it always said (errNoClaudeAuth).
func (a *App) harnessLoginErr(n harness.Name) error {
	login, ok := a.HarnessLogin(n)
	switch {
	case ok:
		return nil
	case n == harness.Claude && login == "":
		return errNoClaudeAuth
	case login == "":
		login = harness.Product(n) + " is not logged in for task sessions"
	}
	return fmt.Errorf("%s: run `%s harness login %s` (or set $%s where atl runs)",
		login, a.AtlCommand(), n, strings.Join(harness.MustGet(n).LoginEnv(), " or $"))
}

// harnessVersionProbe is $0 of the script that prints a harness's version
// in an image (harnessVersionArgs).
const harnessVersionProbe = "atl-harness-version"

// harnessVersionArgs is the docker command (for App.Docker) that prints
// the first line of h's Harness.VersionArgv in image (an image ID): a
// throwaway container, never pulled, with no network, the command line
// the script's arguments.
func harnessVersionArgs(image string, h harness.Harness) []string {
	args := []string{"run", "--rm", "--pull=never", "--network=none", "--entrypoint", "sh", image, "-c",
		`"$@" 2>/dev/null | head -n 1`, harnessVersionProbe}
	return append(args, h.VersionArgv()...)
}

// harnessVersionTimeout bounds one version probe (harnessVersion).
const harnessVersionTimeout = 20 * time.Second

// harnessVersion is h's version in image (an image ID), one line cut to
// 40 runes; "" when the probe fails or takes over harnessVersionTimeout.
func (a *App) harnessVersion(ctx context.Context, image string, h harness.Harness) string {
	ctx, cancel := context.WithTimeout(ctx, harnessVersionTimeout)
	defer cancel()
	out, err := a.docker()(ctx, harnessVersionArgs(image, h)...)
	if err != nil {
		return ""
	}
	return shortLine(out, 40)
}

// CheckManagedImage refuses what only the workspace's own image allows
// (atl harness add, rm): with the sandbox off (no image: the harnesses on
// PATH), without a workspace, or with a custom image ([sandbox] image:
// user-managed).
func (a *App) CheckManagedImage() error {
	switch {
	case a.Sandbox == nil:
		return errors.New("the sandbox is off ($ATL_SANDBOX=off): sessions run the harnesses on PATH, there is no task image; install it there")
	case a.CustomImage() != "":
		return fmt.Errorf("the workspace's task image %s is a user-managed image ([sandbox] image): atl does not build it; add or remove the harness there", a.CustomImage())
	case !a.ManagedImage():
		return errors.New("no workspace: the harnesses of a workspace are its [harnesses.*] tables (pass --workspace)")
	}
	return nil
}

// EnableHarness adds [harnesses.<n>] to the workspace's atelier.toml;
// false when it is there already (workspace.EnableHarness).
func (a *App) EnableHarness(n harness.Name) (bool, error) {
	if err := a.CheckManagedImage(); err != nil {
		return false, err
	}
	return workspace.EnableHarness(a.Workspace.Dir, string(n))
}

// DisableHarness removes [harnesses.<n>] from the workspace's atelier.toml
// (false when there was none) and, when n is the default there, the
// default (clearedDefault). Removing the last enabled harness is refused.
func (a *App) DisableHarness(n harness.Name) (removed, clearedDefault bool, err error) {
	if err := a.CheckManagedImage(); err != nil {
		return false, false, err
	}
	enabled, err := a.EnabledHarnesses()
	if err != nil {
		return false, false, err
	}
	if err := a.CheckRemovable(n, enabled); err != nil {
		return false, false, err
	}
	if removed, err = workspace.DisableHarness(a.Workspace.Dir, string(n)); err != nil {
		return false, false, err
	}
	c, err := workspace.ReadConfig(a.Workspace.Dir)
	if err != nil {
		return removed, false, err
	}
	if h, err := harness.Get(c.Harness); err == nil && h.Name() == n {
		if err := workspace.UnsetHarness(a.Workspace.Dir); err != nil {
			return removed, false, err
		}
		clearedDefault = true
	}
	return removed, clearedDefault, nil
}

// CheckRemovable refuses to disable n when it is the only harness of
// enabled, those the workspace enables (or will, once migrated:
// PlannedHarnesses): a workspace image without one is no use.
func (a *App) CheckRemovable(n harness.Name, enabled []harness.Name) error {
	if len(enabled) == 1 && enabled[0] == n {
		return fmt.Errorf("%s is the only harness the workspace enables: add another first (%s harness add <name>)", harness.Label(n), a.AtlCommand())
	}
	return nil
}

// SetDefaultHarness sets the workspace's default harness (harness in
// atelier.toml; "" unsets it). envOverride: $ATL_HARNESS in the user's
// environment overrides it (preferredHarness).
func (a *App) SetDefaultHarness(name string) (envOverride bool, err error) {
	if a.appliedWorkspace() == "" {
		return false, fmt.Errorf("no workspace: set $%s to choose the default harness", harness.EnvVar)
	}
	if name == "" {
		err = workspace.UnsetHarness(a.Workspace.Dir)
	} else {
		err = workspace.SetHarness(a.Workspace.Dir, name)
	}
	if err != nil {
		return false, err
	}
	_, env := a.HarnessEnvOverride()
	return env, nil
}

// HarnessEnvOverride returns $ATL_HARNESS when the user set it in the
// environment (ok), where it overrides harness in atelier.toml
// (preferredHarness).
func (a *App) HarnessEnvOverride() (name string, ok bool) {
	pref, what := a.preferredHarness()
	return pref, pref != "" && strings.HasPrefix(what, "$")
}

// CheckHarnessEdit is what atl harness add and rm check before changing
// anything: the workspace's own image (CheckManagedImage), and Docker
// answering (whether the workspace is still on the shared image decides
// what the edit writes: WorkspaceImage).
func (a *App) CheckHarnessEdit(ctx context.Context) error {
	if err := a.CheckManagedImage(); err != nil {
		return err
	}
	_, err := a.checkDocker(ctx)
	return err
}

// HarnessSession is a session of a task, for atl harness rm.
type HarnessSession struct {
	Task    string // its slug
	Session string // its name (sessionName)
}

func (s HarnessSession) String() string { return s.Task + "/" + s.Session }

// HarnessSessions returns the sessions of open tasks that run in harness
// n: live (a tagged window), and stopped ones with a conversation, which
// only a resume in n brings back (a session never changes harness).
func (a *App) HarnessSessions(ctx context.Context, n harness.Name) (live, stopped []HarnessSession, err error) {
	tasks, err := a.Store.ListTasks(ctx, model.StatusBacklog, model.StatusActive, model.StatusReview)
	if err != nil {
		return nil, nil, err
	}
	ids := make([]int64, len(tasks))
	for i, t := range tasks {
		ids[i] = t.ID
	}
	byTask, err := a.Store.ListSessionsByTask(ctx, ids)
	if err != nil {
		return nil, nil, err
	}
	tags, err := a.Tmux.TaggedWindows(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("find the running sessions: %w", err)
	}
	for _, t := range tasks {
		for _, s := range byTask[t.ID] {
			if h, err := harness.Of(s.Harness); err != nil || h.Name() != n {
				continue
			}
			hs := HarnessSession{Task: t.Slug, Session: sessionName(s)}
			if _, ok := tags[strconv.FormatInt(s.ID, 10)]; ok {
				live = append(live, hs)
			} else if s.State == model.StateStopped && s.ClaudeSessionID != "" {
				stopped = append(stopped, hs)
			}
		}
	}
	return live, stopped, nil
}
