package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/andreujuanc/atelier/internal/harness"
	"github.com/andreujuanc/atelier/internal/model"
	"github.com/andreujuanc/atelier/internal/sandbox"
	"github.com/andreujuanc/atelier/internal/workspace"
)

// harnessProbe is the $0 of the script that lists, in a task container,
// the harness binaries found on PATH (harnessProbeArgs).
const harnessProbe = "atl-harnesses"

// harnessProbeScript prints, one per line, which of its arguments (the
// harness binaries) are on PATH, with the run dir's bin first, each
// followed by a line with the file it is (its symlinks resolved, where
// readlink can: see claudeVersion); it always succeeds. harnessProbeArgs
// runs it in a task container, imageHarnessProbeArgs in a throwaway
// container of an image.
var harnessProbeScript = `PATH=` + filepath.Dir(sandbox.InBin) + `:$PATH; for b; do p=$(command -v "$b" 2>/dev/null) && printf '%s\n' "$b" && readlink -f "$p" 2>/dev/null; done; exit 0`

// claudeFile matches the file Anthropic's installer puts a Claude Code
// version in (~/.local/share/claude/versions/2.1.335), which ~/.local/bin/claude
// links to.
var claudeFile = regexp.MustCompile(`(?m)^/.*/claude/versions/([0-9]+\.[0-9]+\.[0-9]+)\r?$`)

// claudeVersion is the version of the Claude Code among files, lines with
// the file each harness binary is (symlinks resolved), by its name: nothing
// runs, so a launch can afford it. "" when no name tells (another way to
// install it).
func claudeVersion(files string) string {
	if m := claudeFile.FindStringSubmatch(files); m != nil {
		return m[1]
	}
	return ""
}

// harnessProbeArgs is the docker command (for App.Docker) that prints, one
// per line, which harness binaries are on PATH in container. The PATH is
// a session's (sandbox.ExecArgv): the project's (path, if not "") or the
// container's, after the run dir's bin. The binaries are the script's
// arguments, never part of the script.
func harnessProbeArgs(container, path string) []string {
	args := []string{"exec"}
	if path != "" {
		args = append(args, "-e", "PATH="+path)
	}
	args = append(args, container, "sh", "-c", harnessProbeScript, harnessProbe)
	for _, h := range harness.All() {
		args = append(args, h.Binary())
	}
	return args
}

// parseHarnessProbe returns the harnesses whose binary the output of
// harnessProbeArgs names, in harness.All's order; other lines are ignored.
func parseHarnessProbe(out string) []harness.Name {
	found := map[string]bool{}
	for _, l := range strings.Split(out, "\n") {
		found[strings.TrimSpace(l)] = true
	}
	var names []harness.Name
	for _, h := range harness.All() {
		if found[h.Binary()] {
			names = append(names, h.Name())
		}
	}
	return names
}

func (a *App) lookPath(file string) (string, error) {
	if a.LookPath != nil {
		return a.LookPath(file)
	}
	return exec.LookPath(file)
}

// projectPath is the PATH t's project sets for its sessions ("" for none,
// or a project that does not load: launchEnv warns about that).
func (a *App) projectPath(t *model.Task) string {
	path, _ := a.projectPathSet(t)
	return path
}

// projectPathSet is projectPath and whether t's project sets PATH at all
// (to "" included): then a window gets that PATH (launchEnv), not atl's.
func (a *App) projectPathSet(t *model.Task) (string, bool) {
	pr, err := a.taskProject(t)
	if err != nil || pr == nil {
		return "", false
	}
	path, ok := pr.Env["PATH"]
	return path, ok
}

// lookPathIn is exec.LookPath in the directories of path (a PATH value)
// only: an executable regular file named file in one of them.
func lookPathIn(file, path string) (string, error) {
	for _, dir := range filepath.SplitList(path) {
		if dir == "" || !filepath.IsAbs(dir) {
			continue
		}
		p := filepath.Join(dir, file)
		if fi, err := os.Stat(p); err == nil && fi.Mode().IsRegular() && fi.Mode().Perm()&0o111 != 0 {
			return p, nil
		}
	}
	return "", exec.ErrNotFound
}

// harnessProbeTimeout bounds the harness probe (harnessProbeArgs): a
// docker exec that hangs must not hang a launch.
const harnessProbeTimeout = 20 * time.Second

// availableHarnesses returns the harnesses whose binary is available where
// t's sessions run: in the task's container (its full ID; one docker exec,
// with a session's PATH, at most harnessProbeTimeout) with the sandbox on,
// else here, on the PATH the window gets: the one the project sets for its
// sessions if it sets one (the window looks only there: launchEnv), else
// atl's own (a window atl creates gets the PATH of the tmux client that
// creates it, atl's, not the tmux server's). What the container printed
// reaches an error only on one line, without control characters. version is
// Claude Code's there, if it can be told (claudeVersion).
func (a *App) availableHarnesses(ctx context.Context, t *model.Task, container string) (names []harness.Name, version string, err error) {
	path, set := a.projectPathSet(t)
	if a.Sandbox == nil {
		for _, h := range harness.All() {
			var file string
			var err error
			if set {
				file, err = lookPathIn(h.Binary(), path)
			} else {
				file, err = a.lookPath(h.Binary())
			}
			if err != nil {
				continue
			}
			names = append(names, h.Name())
			if h.Name() == harness.Claude {
				if file, err = filepath.EvalSymlinks(file); err == nil {
					version = claudeVersion(file)
				}
			}
		}
		return names, version, nil
	}
	pctx, cancel := context.WithTimeout(ctx, harnessProbeTimeout)
	defer cancel()
	out, err := a.docker()(pctx, harnessProbeArgs(container, path)...)
	if err != nil {
		return nil, "", fmt.Errorf("look for agent harnesses in the task's container: %s", cleanLine(err.Error()))
	}
	return parseHarnessProbe(out), claudeVersion(out), nil
}

// selection is what selectHarness found for a new session: its harness
// and, with the sandbox on, the full ID of the task's container, which it
// ensured (launch then uses it as it is), the task image it asked about
// (launch asks no more of docker about it), and Claude Code's version there
// ("" unknown: claudeVersion).
type selection struct {
	harness       harness.Harness
	container     string
	image         *launchImage
	claudeVersion string
}

// preferredHarness returns the workspace's preference ($ATL_HARNESS) and
// how to name where it comes from in an error: atelier.toml's harness, or
// the variable when the user set it (a workspace setting from the
// environment, or no workspace).
func (a *App) preferredHarness() (name, what string) {
	name = os.Getenv(harness.EnvVar)
	fromEnv := a.Workspace == nil
	if a.Workspace != nil {
		for _, s := range a.Workspace.Settings {
			if s.Var == harness.EnvVar {
				fromEnv = s.Source == workspace.FromEnv
			}
		}
	}
	if fromEnv {
		return name, "$" + harness.EnvVar
	}
	return name, "workspace harness (harness in atelier.toml)"
}

// selectHarness picks the harness of a new session of t (harness.Select)
// among the ready ones: installed where the session will run and logged
// in (HarnessLogin, as atl harness ls says; cheap: the environment and
// atl's own files). explicit (a --harness flag, a picker's answer) if not
// ""; else, when the caller asks (AskHarness) and several are ready, a
// *harness.ChoiceError preselecting the workspace's default; else the
// default ($ATL_HARNESS), else the only one ready. With the sandbox on
// "installed" is in the task's container, which this starts
// (ensureContainer) if needed; an unknown choice or preference is refused
// before that. None installed, or a choice or preference not installed,
// is an error that says where atl looked and what to do: restart the
// task when its container predates an image that has it
// (predatesImage), else install it; one not logged in says how to log
// in. With the sandbox on, the Docker daemon (and an atl binary for the
// container) is checked first, then Claude Code's login before the
// container starts when Claude is chosen (or preferred, with nobody to
// ask), or is the only candidate (the task image has no agy: imageHasAgy,
// which needs no container). With AskHarness a default that is not ready
// is no error: the ready ones are offered (harness.ChoiceError.Unavailable).
func (a *App) selectHarness(ctx context.Context, t *model.Task, explicit string) (*selection, error) {
	sel := &selection{}
	preferred, preferredWhat := a.preferredHarness()
	asked, what := explicit, "requested harness"
	if asked == "" {
		asked, what = preferred, preferredWhat
	}
	var askedH harness.Harness
	if asked != "" {
		h, err := harness.Get(asked)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", what, err)
		}
		askedH = h
	}
	image, imageFrom := "", ""
	if a.Sandbox != nil {
		if err := a.checkContainerNeeds(ctx); err != nil {
			return nil, fmt.Errorf("sandbox: %w", err)
		}
		var err error
		img := a.newLaunchImage(t)
		if image, imageFrom, err = img.image(ctx); err != nil {
			return nil, fmt.Errorf("sandbox: %w", err)
		}
		// A default the user can be asked past (AskHarness) is not a
		// commitment: Select offers the ready ones when it is not.
		committed := askedH != nil && (explicit != "" || !a.AskHarness)
		claudeOnly := committed && askedH.Name() == harness.Claude
		if !committed {
			// An image whose answer docker cannot give is left to
			// ensureContainer to report.
			if has, err := img.hasAgy(ctx); err == nil && !has {
				claudeOnly = true
			}
		}
		if claudeOnly {
			if err := a.harnessLoginErr(harness.Claude); err != nil {
				return nil, fmt.Errorf("sandbox: %w", err)
			}
		}
		c, err := a.ensureContainer(ctx, t, img)
		if err != nil {
			return nil, fmt.Errorf("sandbox: %w", err)
		}
		sel.container, sel.image = c, img
	}
	avail, version, err := a.availableHarnesses(ctx, t, sel.container)
	if err != nil {
		return nil, err
	}
	sel.claudeVersion = version
	notLoggedIn := map[harness.Name]error{}
	for _, n := range avail {
		if err := a.harnessLoginErr(n); err != nil {
			notLoggedIn[n] = err
		}
	}
	sel.harness, err = harness.Select(harness.Options{Explicit: explicit, Preferred: preferred, PreferredWhat: preferredWhat,
		Installed: avail, NotLoggedIn: notLoggedIn, Ask: a.AskHarness})
	var ce *harness.ChoiceError
	switch {
	case errors.As(err, &ce):
		ce.Workspace, ce.Atl = a.appliedWorkspace() != "", a.AtlCommand()
		return nil, err
	case errors.Is(err, harness.ErrNone), errors.Is(err, harness.ErrNotAvailable):
		where, install := "on PATH", "install it there"
		if _, set := a.projectPathSet(t); set {
			// The window's (availableHarnesses).
			where = "on the PATH project " + t.Project + " sets"
		}
		if a.Sandbox != nil {
			where, install = "in the task's container (image "+image+")", "install it in that image"
			var want harness.Name
			if askedH != nil {
				want = askedH.Name()
			}
			switch {
			case a.predatesImage(ctx, t, sel.container, image, want):
				// The image has it already: the container is older.
				install = "the container predates the current " + image + ", which has it: restart the task onto it with " + a.restartHint(t)
			case strings.HasPrefix(imageFrom, "project "):
				// A project's image is the project's to build.
			case a.ManagedImage():
				// The workspace's own: enable what was asked (else
				// Claude Code) and rebuild.
				if add := notIn(rebuildAgents(avail, askedH), avail); len(add) > 0 {
					install = "enable it in the workspace's image: `" + a.AtlCommand() + " harness add " + string(add[0]) + "`"
				}
			default:
				// The shared one (no workspace), or a [sandbox] image:
				// rebuild it with what it has plus what was asked.
				install = "add it to that image: `" + a.AtlCommand() + " image build --agents " + HarnessList(rebuildAgents(avail, askedH)) + "`"
			}
		}
		if errors.Is(err, harness.ErrNotAvailable) {
			install += ", or choose another with --harness"
		}
		return nil, fmt.Errorf("%w; looked %s: %s", err, where, install)
	case err != nil:
		return nil, err
	}
	return sel, nil
}

// rebuildAgents is what a task image that has avail needs to also run
// asked (nil: none asked; Claude Code when that leaves nothing), in
// harness.All's order.
func rebuildAgents(avail []harness.Name, asked harness.Harness) []harness.Name {
	want := map[harness.Name]bool{}
	for _, n := range avail {
		want[n] = true
	}
	if asked != nil {
		want[asked.Name()] = true
	}
	var out []harness.Name
	for _, h := range harness.All() {
		if want[h.Name()] {
			out = append(out, h.Name())
		}
	}
	if len(out) == 0 {
		out = []harness.Name{harness.Claude}
	}
	return out
}

// sessionHarness is the harness s was started in (harness.Of).
func sessionHarness(s *model.Session) (harness.Harness, error) {
	h, err := harness.Of(s.Harness)
	if err != nil {
		return nil, fmt.Errorf("session %d: %w", s.ID, err)
	}
	return h, nil
}

// checkHarnessAvailable returns an error unless h's binary is available in
// t's container (its full ID; img: the launch's task image), where a
// session of t is resumed: a session is resumed only in the harness it was
// started in. Only a clean answer that it is not there refuses: when the
// probe itself fails (docker hiccups, a timeout) the resume goes ahead, and
// its window shows what fails. A container that predates an image that has
// it (predatesImage, kept for other sessions that run in it) is the case
// to restart the task for; the workspace's own image without it (atl
// harness rm since) is the case to re-add it. With the sandbox off a
// resume does not ask: atl's PATH need not be the window's (launch).
// version is availableHarnesses'.
func (a *App) checkHarnessAvailable(ctx context.Context, t *model.Task, h harness.Harness, container string, img *launchImage) (version string, err error) {
	avail, version, err := a.availableHarnesses(ctx, t, container)
	if err != nil {
		return "", nil
	}
	for _, n := range avail {
		if n == h.Name() {
			return version, nil
		}
	}
	msg := fmt.Sprintf("the session ran in agent harness %s, whose binary %s is no longer found in the task's container", h.Name(), h.Binary())
	image, from, err := img.image(ctx)
	if err != nil {
		return version, nil // docker cannot tell: the resume goes ahead, as on a failed probe
	}
	if a.predatesImage(ctx, t, container, image, h.Name()) {
		return "", fmt.Errorf("%s, which predates the current %s that has it: restart the task onto it with %s, then resume the session", msg, image, a.restartHint(t))
	}
	if !strings.HasPrefix(from, "project ") && a.ManagedImage() {
		// Removed from the workspace (atl harness rm) since.
		return "", fmt.Errorf("%s (image %s): re-add %s to resume the session: `%s harness add %s`", msg, image, h.Name(), a.AtlCommand(), h.Name())
	}
	return "", fmt.Errorf("%s (its image); install it to resume the session", msg)
}

// agyMountMissing returns an error when t's container (its full ID; img:
// the launch's task image) lacks the task's Antigravity config dir at
// ~/.gemini: a container that predates agy in the task image, kept for the
// sessions that run in it (sandbox.Ensure replaces a stale container only
// once none runs). agy there would use the container's own ~/.gemini (not
// the task's login, trust and conversations, which a later container would
// not have either). When docker cannot say, the launch goes ahead.
func (a *App) agyMountMissing(ctx context.Context, t *model.Task, container string, img *launchImage) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	if _, _, err := img.image(ctx); err != nil {
		return nil
	}
	if has, err := img.hasAgy(ctx); err == nil && !has {
		return nil // no agy in the image: nothing to mount (its window fails)
	}
	ctx, cancel := context.WithTimeout(ctx, harnessProbeTimeout)
	defer cancel()
	out, err := a.docker()(ctx, "inspect", "--type", "container", "--format", "{{json .Mounts}}", container)
	if err != nil {
		return nil
	}
	var mounts []struct{ Source, Destination string }
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &mounts); err != nil {
		return nil
	}
	dst, src := filepath.Join(home, ".gemini"), a.Paths.AgyDir(t.Slug)
	for _, m := range mounts {
		if filepath.Clean(m.Destination) == dst && filepath.Clean(m.Source) == src {
			return nil
		}
	}
	return fmt.Errorf("task %s: its container predates Antigravity in the task image and is kept while sessions run in it, so agy would not get the task's own config dir (~/.gemini); "+
		"restart the task onto a new one with %s, or quit its running sessions (the container is replaced once none runs), then start or resume this one", t.Slug, a.restartHint(t))
}

// windowNamer names the windows of h's sessions: <prefix>-<session id>.
func windowNamer(h harness.Harness) func(int64) string {
	return func(id int64) string { return harness.WindowName(string(h.Name()), id) }
}
