package app

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/andreujuanc/atelier/internal/gitx"
	"github.com/andreujuanc/atelier/internal/harness"
	"github.com/andreujuanc/atelier/internal/hook"
	"github.com/andreujuanc/atelier/internal/model"
	"github.com/andreujuanc/atelier/internal/project"
	"github.com/andreujuanc/atelier/internal/sandbox"
	"github.com/andreujuanc/atelier/internal/tmux"
)

// hookBin is the atl path written into a task's hook commands: the running
// binary, or its copy inside the task container when tasks are sandboxed.
func (a *App) hookBin() string {
	if a.Sandbox != nil {
		return sandbox.InBin
	}
	return a.AtlBin
}

func (a *App) docker() sandbox.Runner {
	if a.Docker != nil {
		return a.Docker
	}
	return sandbox.Docker
}

func (a *App) sandboxID(t *model.Task) string {
	return sandbox.ID(t.Slug, a.Paths.TaskDir(t.Slug))
}

// outsideSandbox refuses what atl cannot do from inside a task container
// (there is no tmux server, no canonical clone and no Docker daemon there).
func outsideSandbox(what string) error {
	if sandbox.Inside() {
		return fmt.Errorf("cannot %s from inside a task container; run atl where atelier itself runs", what)
	}
	return nil
}

// sandboxSpecFor describes the task's container, with the task image of a
// launch (img), whose ID it passes on (sandbox.Spec.ImageID) once known.
// It sees, at the same paths as here: the task dir; the git database of each rw repo's canonical clone
// (a worktree keeps its objects and refs there) and each ro repo, read-only;
// and the task's own Claude config dir (Paths.ClaudeDir, see
// seedClaudeDir), as $CLAUDE_CONFIG_DIR; its own Antigravity config dir
// (Paths.AgyDir, see seedAgyDir) at ~/.gemini if the image has agy
// (imageHasAgy), with the token file of the login `atl token --agent
// antigravity` stored (Paths.AgyAuthToken), if any, read-only on top; and
// the host paths of
// $ATL_SANDBOX_MOUNTS (sandbox.ROMounts), read-only. The run dir, with the
// gate's sockets and the atl binary, is at sandbox.RunMount. It does not see the
// host's Docker socket, the SSH agent, other repos, other tasks' dirs, the user's
// Claude config dir (login, other sessions' transcripts), nor atelier's
// database, state or config dirs: atl in there (hooks, status line, notes,
// push, fetch) asks the task's gate, which answers for this task only (see
// hook.TaskServer). Claude Code's token is not part of the spec: it is
// passed to each session by name (see sandboxArgv), and the file `atl
// token` stores it in (Paths.ClaudeToken) is in no mount.
func (a *App) sandboxSpecFor(ctx context.Context, t *model.Task, img *launchImage) (sandbox.Spec, error) {
	image, _, err := img.image(ctx)
	if err != nil {
		return sandbox.Spec{}, err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return sandbox.Spec{}, err
	}
	dir := a.Paths.TaskDir(t.Slug)
	id := a.sandboxID(t)
	spec := sandbox.Spec{
		ID:          id,
		Image:       image,
		User:        sandboxUser(),
		Workdir:     dir,
		PriorImages: a.priorImages(image),
		Env: map[string]string{
			"HOME":            home,
			"DOCKER_HOST":     "unix://" + sandbox.InSocket,
			"DOCKER_BUILDKIT": "0", // the gate does not carry BuildKit sessions
			sandbox.InEnv:     id,
			"ATL_CONTAINER":   sandbox.ContainerName(id),
			// The names the gate allows (see composeEnv); also for what
			// runs in the container without a session's env (docker exec).
			composeVar: sandbox.ComposeProject(id),
		},
	}
	for _, k := range []string{"LANG", "LC_ALL", "TZ"} {
		if v := os.Getenv(k); v != "" {
			spec.Env[k] = v
		}
	}
	// $ATL_CONTEXT describes the place atl runs in, not a task's own
	// container: sandboxed sessions get $ATL_SANDBOX_CONTEXT instead.
	if v := os.Getenv(hook.SandboxContextVar); v != "" {
		spec.Env["ATL_CONTEXT"] = v
	}
	// The user's git config stays outside (it may hold credentials); only
	// who they are goes in, so that commits made in the task are theirs.
	gitDir := dir
	for _, r := range t.Repos {
		if r.Mode != model.ModeRW {
			continue
		}
		if wt, err := a.checkWorktree(ctx, t, r); err == nil {
			gitDir = wt // a repo may set its own identity
			break
		}
	}
	if name := gitx.ConfigValue(ctx, gitDir, "user.name"); name != "" {
		spec.Env["GIT_AUTHOR_NAME"], spec.Env["GIT_COMMITTER_NAME"] = name, name
	}
	if email := gitx.ConfigValue(ctx, gitDir, "user.email"); email != "" {
		spec.Env["GIT_AUTHOR_EMAIL"], spec.Env["GIT_COMMITTER_EMAIL"] = email, email
	}
	same := func(path string, ro bool) {
		spec.Mounts = append(spec.Mounts, sandbox.Mount{Src: path, Dst: path, RO: ro})
	}
	same(dir, false)
	for _, r := range t.Repos {
		repo := a.Paths.RepoPath(r.Name)
		if r.Mode == model.ModeRO {
			same(repo, true)
			continue
		}
		git := filepath.Join(repo, ".git")
		if fi, err := os.Stat(git); err != nil || !fi.IsDir() {
			a.warnf("repo %s: %s is not a directory; git will not work for it in the task container", r.Name, git)
			continue
		}
		same(git, false)
	}
	// With $CLAUDE_CONFIG_DIR set, Claude Code keeps its state file
	// (.claude.json) in that dir too, not in the home directory.
	claude := a.Paths.ClaudeDir(t.Slug)
	if err := os.MkdirAll(claude, 0o700); err != nil {
		return sandbox.Spec{}, err
	}
	same(claude, false)
	spec.Env["CLAUDE_CONFIG_DIR"] = claude
	// Antigravity's config dir is ~/.gemini, which only $HOME moves: the
	// task's own is mounted there (see seedAgyDir) when the image has agy.
	// A container of an image without it keeps the spec it had before
	// (not replaced on upgrade) and the image's own ~/.gemini. An image
	// docker cannot ask is an error: the spec is never guessed.
	hasAgy, err := img.hasAgy(ctx)
	if err != nil {
		return sandbox.Spec{}, err
	}
	spec.ImageID = img.id
	if hasAgy {
		agy := a.Paths.AgyDir(t.Slug)
		if err := os.MkdirAll(agy, 0o700); err != nil {
			return sandbox.Spec{}, err
		}
		spec.Mounts = append(spec.Mounts, sandbox.Mount{Src: agy, Dst: filepath.Join(home, ".gemini")})
		// The login `atl harness login antigravity` stored, read-only on
		// top, at agy's place for it: the task can neither change nor
		// replace it, and atl never reads the task's copy. Only while
		// there is one, so the spec (and the container) changes once
		// when it appears or goes. A new login replaces the stored file
		// (a rename), which a running container never sees through its
		// mount of the old one: the label agyLoginLabel names the login,
		// so the spec changes with it too.
		if tok := a.agyAuthToken(); tok != "" {
			if err := prepareAgyTokenMount(agy); err != nil {
				return sandbox.Spec{}, fmt.Errorf("task %s: Antigravity config dir: %w", t.Slug, err)
			}
			id, err := agyLoginID(tok)
			if err != nil {
				return sandbox.Spec{}, fmt.Errorf("task %s: Antigravity login: %w", t.Slug, err)
			}
			spec.Mounts = append(spec.Mounts, sandbox.Mount{Src: tok, Dst: filepath.Join(home, ".gemini", filepath.FromSlash(agyTokenRel)), RO: true})
			spec.Labels = map[string]string{agyLoginLabel: id}
		}
	}
	spec.Mounts = append(spec.Mounts, sandbox.Mount{Src: a.Paths.RunDir(t.Slug), Dst: sandbox.RunMount, RO: true})
	// What the workspace gives every task, read-only ($ATL_SANDBOX_MOUNTS,
	// checked when atl started).
	for _, m := range a.Sandbox.Mounts {
		same(m, true)
	}
	return spec, nil
}

// sandboxUser is the user ("uid:gid") a task container runs as, and what
// atl runs in it: the user running atl.
func sandboxUser() string { return fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()) }

// composeVar names compose's variable for the project name, which wins over
// a compose file's `name:`, a .env file and the directory's name.
const composeVar = "COMPOSE_PROJECT_NAME"

// composeEnv sets composeVar in env, the environment of something that runs
// in t's container, to the task's Docker namespace
// (sandbox.ComposeProject), over the project's own value: the task's gate
// allows new network and volume names only in it, and two tasks of a
// project (or of a repo, whose directory name compose would take) would
// otherwise collide on every name. A project that sets the variable gets
// one warning per atl process.
func (a *App) composeEnv(t *model.Task, env map[string]string) {
	ns := sandbox.ComposeProject(a.sandboxID(t))
	if v, ok := env[composeVar]; ok && v != ns {
		if _, warned := a.composeWarned.LoadOrStore(t.Project, true); !warned {
			a.warnf("project %s sets %s=%s; sandboxed tasks use their own (%s for task %s): the Docker gate allows names only in it",
				t.Project, composeVar, v, ns, t.Slug)
		}
	}
	env[composeVar] = ns
}

// taskImage returns the image of the task's container and where its name
// comes from: the task's project, else the workspace's (WorkspaceImage:
// $ATL_SANDBOX_IMAGE, else its own image, or the shared one while it has
// none). err: docker cannot tell which (WorkspaceImage): nothing may be
// made or replaced on a guess.
func (a *App) taskImage(ctx context.Context, t *model.Task) (image, from string, err error) {
	if pr, err := a.taskProject(t); err != nil {
		a.warnf("%v; using the default task image", err)
	} else if pr != nil && pr.Image != "" {
		return pr.Image, "project " + t.Project, nil
	}
	if c := a.CustomImage(); c != "" {
		return c, "$ATL_SANDBOX_IMAGE", nil
	}
	image, err = a.sandboxImage(ctx)
	return image, "default", err
}

// launchImage is the task image of one launch of a session of t, asked
// about at most once in it, when first needed: its name (taskImage), then
// whether it has agy with the session PATH (imageHasAgy) and its ID. Each
// asking costs docker calls (docker image inspect), and every step of a
// launch (selectHarness, ensureContainer, agyMountMissing) needs them: so
// they all go by the same image, too. Errors are answers as well. Not safe
// for concurrent use.
type launchImage struct {
	a *App
	t *model.Task

	named      bool
	name, from string
	nameErr    error

	asked  bool
	agy    bool
	agyErr error
	id     string // the image's ID once asked; "" when docker could not tell
}

// newLaunchImage is the task image of a launch of a session of t, not yet
// asked about.
func (a *App) newLaunchImage(t *model.Task) *launchImage { return &launchImage{a: a, t: t} }

// image is taskImage's answer for the launch.
func (li *launchImage) image(ctx context.Context) (name, from string, err error) {
	if !li.named {
		li.name, li.from, li.nameErr = li.a.taskImage(ctx, li.t)
		li.named = true
	}
	return li.name, li.from, li.nameErr
}

// hasAgy is imageHasAgy's answer for the launch's image (image's error
// when that has none); it also tells the image's ID (li.id).
func (li *launchImage) hasAgy(ctx context.Context) (bool, error) {
	if !li.asked {
		name, _, err := li.image(ctx)
		if err != nil {
			return false, err
		}
		li.id, li.agy, li.agyErr = li.a.imageAgy(ctx, name, li.a.projectPath(li.t))
		li.asked = true
	}
	return li.agy, li.agyErr
}

// missingImage is the one line that says image is not on the Docker
// daemon: with the command that builds it, `atl image build`, unless it
// is a project's (from "project ...").
func missingImage(image, from string) error {
	return errors.New("task image " + missingImageDetail(image, from))
}

// unpulledImageMissing is the one line that says the workspace's task
// image is not on the Docker daemon, which atl does not pull (why: for
// whom, and why not, e.g. "for atl learn (it runs the image's claude)").
func unpulledImageMissing(image, why string) error {
	if sandbox.AtlImage(image) {
		return missingImage(image, "default")
	}
	return errors.New("task image " + image + " (from $ATL_SANDBOX_IMAGE) is not on the Docker daemon, and atl does not pull it " + why + ": " +
		"build it with " + sandbox.BuildImage + ", or pull it yourself")
}

func missingImageDetail(image, from string) string {
	if sandbox.AtlImage(image) {
		return image + " is not on the Docker daemon (each task's sessions run in a container made from it); " +
			"build it with: " + sandbox.BuildImage
	}
	if strings.HasPrefix(from, "project ") {
		return image + " (from " + from + ") is not on the Docker daemon and could not be pulled; build or pull it"
	}
	return image + " (from " + from + ") is not on the Docker daemon and could not be pulled; build it with " + sandbox.BuildImage + ", or pull it"
}

// checkDocker returns the Docker daemon's version, or, when it does not
// answer, the one line that says what to do (dockerUnreachable).
func (a *App) checkDocker(ctx context.Context) (version string, err error) {
	version, err = a.docker()(ctx, "version", "--format", "{{.Server.Version}}")
	if err != nil {
		return "", dockerUnreachable(err)
	}
	return version, nil
}

// dockerEndpoint returns the docker CLI's endpoint (its current context's,
// or $DOCKER_HOST) when it is not the gate's upstream socket
// (sandbox.UpstreamSocket), else "". atl's docker calls go to the endpoint,
// tasks' Docker API through the gate to the socket: with a context that
// names another daemon (contexts are not supported) task containers run on
// one daemon and what they create on the other. "" too when docker cannot
// tell.
func (a *App) dockerEndpoint(ctx context.Context) string {
	host, err := a.docker()(ctx, "context", "inspect", "--format", "{{.Endpoints.docker.Host}}")
	if err != nil || host == "" {
		return ""
	}
	up := sandbox.UpstreamSocket()
	if p, ok := strings.CutPrefix(host, "unix://"); ok {
		if p == up {
			return ""
		}
		fi, perr := os.Stat(p)
		fu, uerr := os.Stat(up)
		if perr == nil && uerr == nil && os.SameFile(fi, fu) {
			return ""
		}
	}
	return host
}

// dockerUnreachable is the one line that says the sandbox cannot reach the
// Docker daemon, with docker's reason, and what to do. The sandbox is on
// without the user asking for it, so it says why Docker is needed, and it is
// the one place that names the way out, $ATL_SANDBOX=off.
func dockerUnreachable(err error) error {
	return fmt.Errorf("cannot reach Docker, which runs each task's sessions in the task's own container (%s): "+
		"start Docker or give atl access to it, or set ATL_SANDBOX=off to run sessions without a container",
		strings.Join(strings.Fields(err.Error()), " "))
}

// checkAtlBin refuses an atl binary that cannot run in a task container
// (it is copied there, see sandbox.InstallBin): one line that says how to
// build one that can.
func (a *App) checkAtlBin(path string) error {
	check := a.CheckBin
	if check == nil {
		check = sandbox.CheckStaticBin
	}
	if err := check(path); err != nil {
		return sandbox.StaticBinError(err)
	}
	return nil
}

// checkSandboxNeeds refuses, one line each and in this order, to start a
// container for Claude Code without a Docker daemon (without one, `atl
// token` would not help), an atl binary that runs in it (checkAtlBin) or a
// Claude Code token (claudeAuth).
func (a *App) checkSandboxNeeds(ctx context.Context) error {
	if err := a.checkContainerNeeds(ctx); err != nil {
		return err
	}
	_, err := a.claudeAuth()
	return err
}

// checkContainerNeeds is checkSandboxNeeds without the token: what any task
// container needs.
func (a *App) checkContainerNeeds(ctx context.Context) error {
	if _, err := a.checkDocker(ctx); err != nil {
		return err
	}
	return a.checkAtlBin(a.AtlBin)
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// ensureSandbox makes the task's gate and container run, creating them if
// needed, and returns the container's full ID. A container that predates a
// change to the task's repos is replaced when no session runs in it;
// otherwise it is kept and a warning says so. A container that has the
// task container's name but is not atl's own (sandbox.Agent) is an error,
// and left alone. A new container gets its Claude dir seeded first
// (seedClaudeDir). Without a Docker daemon (checked first) or an atl
// binary that runs in the container (a static Linux one, see checkAtlBin)
// nothing is started. A session's harness needs more (Claude Code a token:
// claudeAuth), which its launch checks: which harness runs is asked of the
// container (selectHarness).
func (a *App) ensureSandbox(ctx context.Context, t *model.Task) (string, error) {
	if err := a.checkContainerNeeds(ctx); err != nil {
		return "", err
	}
	return a.ensureContainer(ctx, t, nil)
}

// ensureContainer is ensureSandbox once its needs are checked, with the
// task image of the launch it is part of (img; nil: one of its own).
func (a *App) ensureContainer(ctx context.Context, t *model.Task, img *launchImage) (string, error) {
	if img == nil {
		img = a.newLaunchImage(t)
	}
	runDir := a.Paths.RunDir(t.Slug)
	if err := sandbox.MakeRunDir(runDir); err != nil {
		return "", err
	}
	// The run dir is named by a hash: say whose it is.
	if err := os.WriteFile(filepath.Join(runDir, "task"), []byte(t.Slug+"\n"), 0o644); err != nil {
		return "", err
	}
	if err := sandbox.InstallBin(a.AtlBin, runDir); err != nil {
		return "", fmt.Errorf("install atl for the task container: %w", err)
	}
	// Before the container can reach the repos' config (see pinOrigin).
	if err := a.pinOrigins(ctx, t); err != nil {
		return "", err
	}
	// Other tasks' containers mount the clones' .git too: a prune there
	// must keep this task's worktrees.
	if err := a.worktreeProblems([]model.Task{*t}, true); err != nil {
		a.warnf("%v", err)
	}
	startGate := a.StartGate
	if startGate == nil {
		startGate = sandbox.Start
	}
	if err := startGate(a.AtlBin, t.Slug, t.ID, runDir, a.gateLog(t), a.Sandbox.Mounts); err != nil {
		return "", err
	}
	image, from, err := img.image(ctx)
	if err != nil {
		return "", err
	}
	// The spec asks the image whether it has agy (imageHasAgy), pulling it
	// first if docker run would.
	spec, err := a.sandboxSpecFor(ctx, t, img)
	var noImage *missingImageError
	if errors.As(err, &noImage) {
		if noImage.pull != nil {
			return "", fmt.Errorf("%w (docker pull: %s)", missingImage(image, from), cleanLine(noImage.pull.Error()))
		}
		return "", missingImage(image, from)
	}
	if err != nil {
		return "", err
	}
	// A container that predates a change is in use while sessions run in
	// it. One that only predates a rebuilt image (every rebuild makes them
	// so, unasked) is in use too while anything runs in it (taskActivity,
	// as atl restart asks): a dev server a closed session left running is
	// not ended unasked.
	busy := func(imageOnly bool) bool {
		live, err := a.hasLiveWindow(ctx, t, tmux.SessionName(t.Slug))
		if err != nil || live || !imageOnly {
			return err != nil || live
		}
		running, err := a.taskActivity(ctx, t)
		return err != nil || len(running) > 0
	}
	// A new container needs its image: atl's are never pulled (they are
	// built for the user), others docker may pull. One made in place of an
	// old one (Ensure removed it) may leave an old image of the workspace
	// unused: removed once the new one runs (CleanImages).
	replaced := false
	run := func(ctx context.Context, args ...string) (string, error) {
		if len(args) > 0 && args[0] == "rm" {
			replaced = true
		}
		return a.docker()(ctx, args...)
	}
	container, stale, err := a.ensureAgentContainer(ctx, run, spec, busy, func() error { return a.seedClaudeDir(t) },
		func() error { return missingImage(spec.Image, from) }, "task container")
	if err != nil {
		return "", err
	}
	if replaced {
		a.CleanImages(ctx)
	}
	if stale {
		a.warnf("task %s: its container predates a change (repos, a rebuilt image, atl paths or environment, an Antigravity login, or $%s); it is replaced at a later session start once nothing runs in it, or now (restarting its sessions) with %s",
			t.Slug, sandbox.MountsVar, a.restartHint(t))
	}
	return container, nil
}

// ensureAgentContainer runs sandbox.Ensure (with run and busy) for one of
// atl's containers (a task's, the assistant's or the learner's) and makes
// what it fails with one line: a container that is not atl's own
// (sandbox.ErrNotAgent) as it is, an image not on the Docker daemon as
// missing says, anything else as what's (e.g. "task container"). A new
// container is seeded (seed) once its image is known to be there when
// docker run would not pull it (spec.NoPull, or atl's own image, built for
// the user).
func (a *App) ensureAgentContainer(ctx context.Context, run sandbox.Runner, spec sandbox.Spec, busy func(imageOnly bool) bool,
	seed, missing func() error, what string) (container string, stale bool, err error) {
	fresh := func() error {
		if spec.NoPull || sandbox.AtlImage(spec.Image) {
			if gone, err := sandbox.ImageMissing(ctx, a.docker(), spec.Image); err == nil && gone {
				return missing()
			}
		}
		return seed()
	}
	container, stale, err = sandbox.Ensure(ctx, run, spec, busy, fresh)
	if err != nil {
		if errors.Is(err, sandbox.ErrNotAgent) {
			return "", false, err
		}
		if gone, ierr := sandbox.ImageMissing(ctx, a.docker(), spec.Image); ierr == nil && gone {
			return "", false, missing()
		}
		return "", false, fmt.Errorf("%s (image %s): %w", what, spec.Image, err)
	}
	return container, stale, nil
}

// removeAgentContainer removes the container of id, one of atl's own (see
// sandbox.Agent); one that is not there is fine. It runs on, for up to 30
// s, even when ctx has ended (an interrupted atl learn).
func (a *App) removeAgentContainer(ctx context.Context, id string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	c, err := sandbox.Agent(ctx, a.docker(), id)
	if sandbox.IsNoSuch(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if _, err := a.docker()(ctx, "rm", "-f", c.ID); err != nil && !sandbox.IsNoSuch(err) {
		return err
	}
	return nil
}

// restartHint names how to restart t onto a new container now
// (RestartTask): the command, and the TUI's key.
func (a *App) restartHint(t *model.Task) string {
	return "`" + a.AtlCommand() + " restart " + t.Slug + "` (S in the TUI)"
}

// predatesImage reports whether t's container (container, its full ID)
// predates the image it would be made from now (image, taskImage) and
// that image has want ("": any harness) on a session's PATH: then a
// harness missing from the container is the old image's doing, and
// restarting the task (restartHint) is the fix, not a rebuild. False
// whenever docker cannot tell.
func (a *App) predatesImage(ctx context.Context, t *model.Task, container, image string, want harness.Name) bool {
	c, err := sandbox.Agent(ctx, a.docker(), a.sandboxID(t))
	if err != nil || c.ID != container || c.Image == "" {
		return false
	}
	cur, err := a.imageID(ctx, image)
	if err != nil || cur == c.Image {
		return false
	}
	pctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	out, err := a.docker()(pctx, imageHarnessProbeArgs(cur, a.projectPath(t))...)
	if err != nil {
		return false
	}
	has := parseHarnessProbe(out)
	if want == "" {
		return len(has) > 0
	}
	return slices.Contains(has, want)
}

func (a *App) gateLog(t *model.Task) string {
	return filepath.Join(a.Paths.StateDir, "gate-"+t.Slug+".log")
}

// removeSandbox removes the task's container, everything the task created
// through its gate, the gate and the run dir, empties the task's Claude
// dir but for its transcripts (pruneClaudeDir) and its Antigravity config
// dir but for its conversation logs (pruneAgyDir). It runs for any task that
// has a run dir, so a task started while the sandbox was on is cleaned up
// after it was switched off. Failures are warnings: they never keep a task
// open.
func (a *App) removeSandbox(ctx context.Context, t *model.Task) {
	runDir := a.Paths.RunDir(t.Slug)
	if a.Sandbox == nil && !fileExists(runDir) && !fileExists(a.Paths.ClaudeDir(t.Slug)) && !fileExists(a.Paths.AgyDir(t.Slug)) {
		return
	}
	// The conversations of its agy sessions: their transcripts are kept.
	agyIDs, err := a.agyConversationIDs(ctx, t)
	if err != nil {
		a.warnf("task %s: its Antigravity conversations: %v; their transcripts are not kept", t.Slug, err)
	}
	// The containers go first: then nothing writes to the config dirs.
	defer a.pruneAgyDir(t, agyIDs)
	defer a.pruneClaudeDir(t)
	// The gate before them: a container of the task with the gate's socket
	// could otherwise create another after Cleanup has listed them, which
	// would outlive the task (and the removal of its worktrees, mounted).
	if err := sandbox.StopAndWait(runDir, 15*time.Second); err != nil {
		a.warnf("task %s: stop its gate: %v", t.Slug, err)
	}
	if err := sandbox.Cleanup(ctx, a.docker(), a.sandboxID(t)); err != nil {
		a.warnf("task %s: clean up its containers: %v", t.Slug, err)
	}
	if err := os.RemoveAll(runDir); err != nil {
		a.warnf("%v", err)
	}
	if err := os.Remove(a.gateLog(t)); err != nil && !errors.Is(err, os.ErrNotExist) {
		a.warnf("%v", err)
	}
}

// killSessionProcs ends what session id started in the task's container
// (sandbox.KillSessionArgs): its window is gone, and dockerd keeps what a
// dead docker exec client started running, so Claude would go on there with
// nobody attached, and a resume would run a second Claude on the same
// conversation and worktree. A container that is not there or not running
// has nothing to end; one that has the name but is not atl's own
// (sandbox.Agent) is not touched; other failures are warnings. Nothing the
// container prints is used.
func (a *App) killSessionProcs(ctx context.Context, t *model.Task, id int64) {
	if a.Sandbox == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	c, err := sandbox.Agent(ctx, a.docker(), a.sandboxID(t))
	if err == nil && c.Running {
		_, err = a.docker()(ctx, sandbox.KillSessionArgs(c.ID, id)...)
	}
	if err != nil && !noContainer(err) {
		a.warnf("task %s: end what session %d left running in its container: %v", t.Slug, id, err)
	}
}

// scriptContainer returns the full ID of the task container the project's
// setup and teardown scripts run in (ensureSandbox: started, or
// created, if it is not running, or was made from another spec), or "" when
// the sandbox is off: they then run here. The task controls the worktree
// they run in (a compose file, a Makefile, npm's lifecycle scripts): on the
// host they would run its code outside the sandbox, with the Docker socket.
func (a *App) scriptContainer(ctx context.Context, t *model.Task) (string, error) {
	if a.Sandbox == nil {
		return "", nil
	}
	c, err := a.ensureSandbox(ctx, t)
	if err != nil {
		return "", fmt.Errorf("cannot start the task's container to run it in: %w", err)
	}
	return c, nil
}

// runInContainer runs script in the task's container (by its full ID) with
// docker exec (sandbox.ScriptArgs): as the user sessions run as, in dir,
// with vars over the container's own environment and nothing of atl's.
// vars go by name (scriptExecEnv): a project's [env] is not on the docker
// client's command line, which ps shows every local user for the whole run.
// Its output and exit status are the script's, as with project.RunScript.
// On a cancelled ctx the script's processes in the container end first
// (sandbox.KillScriptArgs), then the docker client: dockerd keeps running
// what a dead client started.
func (a *App) runInContainer(ctx context.Context, t *model.Task, container, dir string, vars map[string]string, script string, out io.Writer) error {
	if strings.TrimSpace(script) == "" {
		return nil
	}
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return err
	}
	run := hex.EncodeToString(b)
	var killErr error // set in kill; read after project.Run, which waits for it
	kill := func() {
		kctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		if _, err := a.docker()(kctx, sandbox.KillScriptArgs(container, run)...); err != nil && !noContainer(err) {
			killErr = err
		}
	}
	keys, env := scriptExecEnv(vars)
	argv := append([]string{"docker"}, sandbox.ScriptArgs(container, sandboxUser(), dir, keys, run, script)...)
	err := project.Run(ctx, argv, "", env, out, kill)
	if killErr != nil {
		a.warnf("task %s: end the interrupted script in its container: %v", t.Slug, killErr)
	}
	return err
}

// scriptExecEnv splits a script's vars for sandbox.ScriptArgs: keys, its
// envKeys, and env, the docker client's environment (atl's with vars over
// it), from which docker exec takes the values of the variables keys names.
// Those the docker client itself reads (dockerClientVar) would change where
// and how it runs if they were in its environment: they go by value
// (NAME=VALUE in keys), and so do tmux.PaneVars, as in sandboxArgv.
func scriptExecEnv(vars map[string]string) (keys, env []string) {
	env = os.Environ()
	for k, v := range vars {
		if dockerClientVar(k) || slices.Contains(tmux.PaneVars, k) {
			keys = append(keys, k+"="+v)
			continue
		}
		keys = append(keys, k)
		env = append(env, k+"="+v) // the last wins (os/exec)
	}
	return keys, env
}

// dockerClientVar reports whether the docker CLI reads variable k (its own
// DOCKER_*, HOME for its config, the proxy and TLS variables of Go's
// net/http and crypto/tls, GODEBUG) or the dynamic loader does (LD_*).
func dockerClientVar(k string) bool {
	switch strings.ToUpper(k) {
	case "HOME", "HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "ALL_PROXY", "SSL_CERT_FILE", "SSL_CERT_DIR", "GODEBUG":
		return true
	}
	return strings.HasPrefix(k, "DOCKER_") || strings.HasPrefix(k, "LD_")
}

// noContainer reports whether a docker exec failed because the container is
// not there or not running.
func noContainer(err error) bool {
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "no such container") || strings.Contains(s, "is not running")
}

// sandboxArgv wraps a Claude command line so that it runs in the task's
// container, passing on the window's environment (env's keys) and the
// variables named in auth (see sandboxAuth). All go by name only: docker
// exec takes their values from the window's environment, so a token is on
// no command line and not in the container's stored config, and a new one
// reaches the next session without a new container. But for env's
// tmux.PaneVars (a project's PATH, SHELL), which are the container's and
// which tmux would not give the window anyway (see sandboxWindowEnv): they
// go by value.
func (a *App) sandboxArgv(container, dir string, env, auth map[string]string, argv []string) []string {
	keys := make([]string, 0, len(env)+len(auth))
	for k, v := range env {
		if slices.Contains(tmux.PaneVars, k) {
			k += "=" + v
		}
		keys = append(keys, k)
	}
	for k := range auth {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return sandbox.ExecArgv(container, dir, keys, argv)
}

// sandboxWindowEnv is env without its tmux.PaneVars, for the window of a
// sandboxed session: what runs there (sh, tmux, docker) runs where atl runs,
// with atl's PATH and SHELL; sandboxArgv passes env's to the container.
func sandboxWindowEnv(env map[string]string) map[string]string {
	out := maps.Clone(env)
	for _, k := range tmux.PaneVars {
		delete(out, k)
	}
	return out
}
