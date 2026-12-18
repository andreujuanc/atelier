package app

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/andreujuanc/atelier/internal/config"
	"github.com/andreujuanc/atelier/internal/gitx"
	"github.com/andreujuanc/atelier/internal/harness"
	"github.com/andreujuanc/atelier/internal/hook"
	"github.com/andreujuanc/atelier/internal/model"
	"github.com/andreujuanc/atelier/internal/sandbox"
	"github.com/andreujuanc/atelier/internal/store"
	"github.com/andreujuanc/atelier/internal/tmux"
	"github.com/andreujuanc/atelier/internal/workspace"
)

// Check is one result of Doctor. OK is false only for failures; a warning
// has OK and Warn both true.
type Check struct {
	Name   string
	OK     bool
	Warn   bool
	Detail string
}

const checkTimeout = 5 * time.Second

func pass(name, detail string) Check { return Check{Name: name, OK: true, Detail: detail} }
func warn(name, detail string) Check { return Check{Name: name, OK: true, Warn: true, Detail: detail} }
func fail(name, detail string) Check { return Check{Name: name, Detail: detail} }

// Doctor checks the external tools, directories and database atelier needs.
// It does not use a.Store (it opens the database itself), so it works on an
// App whose store failed to open. Without a workspace (a.WorkspaceErr) it
// checks what does not need one: the tools, $ATL_CONTEXT and the sandbox's
// host side (checkSandbox).
func (a *App) Doctor(ctx context.Context) []Check {
	// With the sandbox on, the agent harnesses run in containers only
	// (task sessions, the assistant, atl harness login): no rows for them
	// where atl runs; which are in the task image is checked when a
	// session starts. A $ATL_SANDBOX atl refuses counts as on (any value
	// but off means on): the sandbox row fails, saying why.
	sb, sbErr := sandbox.FromEnv()
	boxed := sb != nil || sbErr != nil
	type tool struct {
		name string
		args []string
		ver  func(out string) Check
	}
	tools := []tool{
		{"git", []string{"--version"}, nil},
		{"tmux", []string{"-V"}, checkTmuxVersion},
	}
	if boxed {
		// With the sandbox off atl calls docker only to clear what a task
		// left there while it was on, and does without when it fails.
		tools = append(tools, tool{"docker", []string{"--version"}, nil})
	}
	// With the sandbox off, a row per harness, named by its binary: its
	// version probe (VersionArgv, after the binary).
	row := map[harness.Name]int{}
	if !boxed {
		for _, h := range harness.All() {
			row[h.Name()] = len(tools)
			tools = append(tools, tool{h.Binary(), h.VersionArgv()[1:], nil})
		}
	}
	tools = append(tools, tool{"gh", []string{"--version"}, nil})
	checks := make([]Check, len(tools))
	var wg sync.WaitGroup
	for i, tl := range tools {
		wg.Add(1)
		go func() {
			defer wg.Done()
			checks[i] = checkTool(ctx, tl.name, tl.args, tl.ver)
		}()
	}
	wg.Wait()
	// Antigravity rows only for those who may use it (agyRelevant): a
	// Claude-only setup hears nothing of it.
	var showAgy bool
	if boxed {
		_, err := exec.LookPath(harness.MustGet(harness.Antigravity).Binary())
		showAgy = a.agyRelevant(err == nil)
	} else {
		claude, agy := row[harness.Claude], row[harness.Antigravity]
		showAgy = a.agyRelevant(checks[agy].OK && !checks[agy].Warn)
		checks[claude], checks[agy] = hostHarnessChecks(checks[claude], checks[agy])
		if !showAgy {
			checks = slices.Delete(checks, agy, agy+1)
		}
	}
	if a.WorkspaceErr != nil {
		// No workspace, no paths: none of its checks below.
		checks = append(checks, fail("workspace", a.WorkspaceErr.Error()))
	} else {
		if a.Workspace != nil {
			checks = append(checks, workspaceChecks(a.Workspace)...)
		} else if a.Paths.Workspace != "" {
			checks = append(checks, pass("workspace", a.Paths.Workspace))
		}
		checks = append(checks,
			a.checkTasksDir(),
			a.checkReposDir(),
			a.checkDB(ctx),
			a.checkPortOffsets(ctx),
			a.checkWorktrees(ctx),
			a.checkStateDir(),
		)
		checks = append(checks, a.checkTmuxServer(ctx)...)
		checks = append(checks, a.checkRepoConfigs(ctx)...)
	}
	if os.Getenv("ATL_CONTEXT") != "" || os.Getenv(hook.SandboxContextVar) != "" {
		checks = append(checks, checkEnvContext())
	}
	checks = append(checks, a.checkSandbox(ctx)...)
	if !showAgy {
		checks = slices.DeleteFunc(checks, func(c Check) bool { return c.Name == agyAuthCheck })
	}
	return checks
}

// checkSandbox reports the sandbox mode (on unless $ATL_SANDBOX=off) and,
// when it is on, whether the Docker daemon and the default task image are
// usable, Claude Code has a token for task sessions and how Antigravity
// sessions authenticate (checkAgyAuth). Without a workspace
// (a.WorkspaceErr) only the host's side: the atl binary, the mounts, Docker
// and the gate transport; the rest is the workspace's (its tasks, image,
// logins and Claude dirs, in its run dir).
func (a *App) checkSandbox(ctx context.Context) []Check {
	const name = "sandbox"
	if sandbox.Inside() {
		return []Check{pass(name, "inside a task container")}
	}
	sb, err := sandbox.FromEnv()
	if err != nil {
		return []Check{fail(name, err.Error())}
	}
	if sb == nil {
		checks := []Check{pass(name, "off ($ATL_SANDBOX=off): task sessions run next to atl; this mode is going away")}
		if strings.TrimSpace(os.Getenv(sandbox.MountsVar)) != "" {
			checks = append(checks, warn(mountsCheck, "$"+sandbox.MountsVar+" is set, but with the sandbox off nothing is mounted"))
		}
		return checks
	}
	mode := "docker"
	if strings.TrimSpace(os.Getenv("ATL_SANDBOX")) == "" {
		mode += " (the default)"
	}
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	checks := []Check{pass(name, mode+": each task's sessions run in the task's own container"), a.checkAtlBinary(ctx), a.checkSandboxMounts()}
	ws := a.WorkspaceErr == nil
	if ver, err := a.checkDocker(ctx); err != nil {
		checks = append(checks, fail(dockerCheck, err.Error()))
	} else {
		if host := a.dockerEndpoint(ctx); host != "" {
			upstream := "(the unix socket $DOCKER_HOST or else the current docker context names, else /var/run/docker.sock): " +
				"point DOCKER_HOST or the docker context at a local daemon's unix socket"
			if !sandbox.FollowsContext {
				upstream = "($DOCKER_HOST's unix socket, else /var/run/docker.sock; docker contexts are not supported): " +
					"set DOCKER_HOST=unix://<the daemon's socket>, or run `docker context use default`"
			}
			checks = append(checks, warn(dockerCheck, ver+" via "+host+" (docker's current context or $DOCKER_HOST), "+
				"but tasks' Docker API goes to "+sandbox.UpstreamSocket()+" "+upstream))
		} else {
			checks = append(checks, pass(dockerCheck, ver+" via "+sandbox.UpstreamSocket()))
		}
		checks = append(checks, a.checkGateTransport(ctx, sb.Transport)...)
		if ws && sb.Transport.TCP {
			checks = append(checks, a.checkRelays(ctx))
		}
		if ws {
			checks = append(checks, a.checkDockerLeftovers(ctx), a.checkTaskImage(ctx))
		}
	}
	if !ws {
		return checks
	}
	tok := a.checkClaudeToken()
	if !tok.OK && agyPreferred() {
		// Sessions run Antigravity: only Claude Code sessions, the
		// assistant and atl learn need the token.
		tok = warn(tok.Name, tok.Detail+" (only Claude Code sessions, the assistant and atl learn need it)")
	}
	mounts, _ := sandbox.CheckROMounts(a.Paths)
	checks = append(checks, tok, checkAgyAuth(a.harnessLogin(harness.Antigravity), mounts))
	detail := "each task has its own, in " + filepath.Dir(a.Paths.ClaudeDir("x"))
	if user := config.ClaudeConfigDir(); user != "" {
		detail += "; your setup is copied from " + user
	}
	checks = append(checks, pass("claude config", detail))
	return checks
}

// dockerCheck is the name of checkSandbox's check of the Docker daemon;
// "docker" is the CLI's row among the tools.
const dockerCheck = "docker daemon"

// checkTaskImage says whether the workspace's task image (WorkspaceImage)
// is on the Docker daemon.
func (a *App) checkTaskImage(ctx context.Context) Check {
	const name = "task image"
	// When WorkspaceImage cannot tell, its error is docker's on an image
	// inspect that ImageMissing would only repeat.
	tag, legacy, err := a.WorkspaceImage(ctx)
	if err != nil {
		return warn(name, err.Error())
	}
	switch missing, err := sandbox.ImageMissing(ctx, a.docker(), tag); {
	case err != nil:
		return warn(name, err.Error())
	case missing && sandbox.AtlImage(tag):
		return fail(name, missingImageDetail(tag, "default"))
	case missing:
		return warn(name, tag+" (from $ATL_SANDBOX_IMAGE) is not on the Docker daemon (docker will try to pull it); build it with "+sandbox.BuildImage+", or pull it")
	case legacy:
		return warn(name, tag+": the shared legacy image; this workspace has no own image yet: rebuild to move to "+a.OwnImage()+" with `"+a.AtlCommand()+" image build`")
	}
	return pass(name, tag)
}

// checkGateTransport reports how task containers reach their gates (see
// sandbox.Transport), when that is not the unix transport on Linux, which
// needs nothing: tcp, with what it needs of the host (Linux: a gate on an
// address containers reach) and of Docker (Engine 26 for nested containers
// that mount the Docker socket); unix where Docker runs in a VM, which
// cannot work. Docker answers when it is called.
func (a *App) checkGateTransport(ctx context.Context, t sandbox.Transport) []Check {
	const name = "gate transport"
	if !t.TCP {
		if runtime.GOOS == "linux" {
			return nil
		}
		return []Check{fail(name, "unix ($"+sandbox.TransportVar+"): task containers cannot reach their gate's unix sockets where Docker runs them in a VM; "+
			"unset $"+sandbox.TransportVar+" (tcp is the default here)")}
	}
	host := t.Host + " ($" + sandbox.GateHostVar + ")"
	if t.HostVM != "" {
		host = t.Host + " (for " + t.HostVM + "; $" + sandbox.GateHostVar + " sets another)"
	}
	detail := "tcp: each gate also listens on " + t.Listen + " ($" + sandbox.ListenVar + "), with a key of its own, and task containers dial " +
		host + " through `atl relay`, their main command"
	if addr, err := netip.ParseAddrPort(t.Listen); err == nil && addr.Addr().IsLoopback() && runtime.GOOS == "linux" {
		return []Check{warn(name, detail+"; on Linux containers do not reach the host's loopback: set $"+sandbox.ListenVar+
			" to the Docker bridge's gateway address, as `docker network inspect bridge` shows it (172.17.0.1:0, say)")}
	}
	api, err := a.docker()(ctx, "version", "--format", "{{.Server.APIVersion}}")
	switch {
	case err != nil:
		return []Check{warn(name, detail+"; cannot tell the Docker daemon's API version: "+err.Error())}
	case sandbox.APIBefore(strings.TrimSpace(api), sandbox.SubpathAPI):
		return []Check{warn(name, detail+"; containers a task starts cannot mount the Docker socket: that needs Docker Engine 26 or later "+
			"(API "+sandbox.SubpathAPI+"), this daemon's API is "+strings.TrimSpace(api))}
	}
	return []Check{pass(name, detail)}
}

// checkRelays names, with the tcp transport, the open tasks and the
// assistant whose container runs the relay of another atl than this one:
// it speaks another version of the gate's protocol (sandbox.GateProtocol),
// or is from before atl labelled containers with it. A gate of this atl
// may refuse that relay, and Docker and atl in the container fail then.
// Such a container is stale: replaced at the next session start while
// none runs in it (sandbox.Ensure), or now by atl restart.
func (a *App) checkRelays(ctx context.Context) Check {
	const name = "task relays"
	st, err := store.OpenReadOnly(a.Paths.DB, readOnlyBusy)
	if err != nil {
		return warn(name, fmt.Sprintf("cannot read this workspace's tasks: %v", err))
	}
	defer st.Close()
	tasks, err := st.ListTasks(ctx, model.StatusBacklog, model.StatusActive, model.StatusReview)
	if err != nil {
		return warn(name, fmt.Sprintf("cannot read this workspace's tasks: %v", err))
	}
	ids := []string{a.assistantID()}
	names := map[string]string{a.assistantID(): "the assistant"}
	for i := range tasks {
		id := a.sandboxID(&tasks[i])
		ids = append(ids, id)
		names[id] = tasks[i].Slug
	}
	found, _, err := sandbox.Agents(ctx, a.docker(), ids)
	if err != nil {
		return warn(name, fmt.Sprintf("cannot list the task containers: %s", cleanLine(err.Error())))
	}
	var old []string
	for _, id := range ids {
		c, ok := found[id]
		switch {
		case !ok || c.Relay == sandbox.GateProtocol:
		case c.Relay == "":
			old = append(old, names[id]+" (version unknown: made before atl labelled it)")
		default:
			old = append(old, names[id]+" (version "+c.Relay+")")
		}
	}
	if len(old) == 0 {
		return pass(name, "every task container's relay speaks this atl's version of the gate's protocol ("+sandbox.GateProtocol+")")
	}
	return warn(name, strings.Join(old, ", ")+": the container's relay is of another atl than this one, which speaks version "+sandbox.GateProtocol+
		" of the gate's protocol: its gate may refuse that relay, and Docker and atl in the container fail. A task's container is replaced "+
		"at its next session start while no session runs in it, or now (its sessions resumed) by `"+a.AtlCommand()+" restart <task>`; "+
		"the assistant's when it starts with its window closed")
}

const mountsCheck = "sandbox mounts"

// checkSandboxMounts lists the host paths every task gets read-only
// ($ATL_SANDBOX_MOUNTS, resolved), and fails naming each one that is
// missing or refused, and why (see sandbox.ROMounts).
func (a *App) checkSandboxMounts() Check {
	paths, errs := sandbox.CheckROMounts(a.Paths)
	if len(errs) > 0 {
		msgs := make([]string, len(errs))
		for i, err := range errs {
			if inner := errors.Unwrap(err); inner != nil {
				err = inner // without the variable's name, said once
			}
			msgs[i] = err.Error()
		}
		detail := "$" + sandbox.MountsVar + ": " + strings.Join(msgs, "; ")
		if len(paths) > 0 {
			detail += "; the others are fine: " + strings.Join(paths, ", ")
		}
		return fail(mountsCheck, detail+" (atl does not start until this is fixed)")
	}
	if len(paths) == 0 {
		return pass(mountsCheck, "none ($"+sandbox.MountsVar+" is unset)")
	}
	return pass(mountsCheck, strings.Join(paths, ", ")+": read-only in every task (they must be at the same paths on the host)")
}

// agyPreferred reports whether sessions are set to run Antigravity: the
// workspace's harness ($ATL_HARNESS) is it. Credentials for agy in the
// environment say nothing about which harness runs.
func agyPreferred() bool {
	h, err := harness.Get(os.Getenv(harness.EnvVar))
	return err == nil && h.Name() == harness.Antigravity
}

// agyRelevant reports whether doctor has anything to say about
// Antigravity: sessions are set to run it ($ATL_HARNESS), credentials for
// agy are set or stored (atl harness login), agy is found where atl runs (found), or the task image is
// known to have it (imageHasAgy's remembered answer: no docker call).
func (a *App) agyRelevant(found bool) bool {
	if found || agyPreferred() || a.harnessLogin(harness.Antigravity).loggedIn() {
		return true
	}
	sb, err := sandbox.FromEnv()
	if err != nil || sb == nil {
		return false
	}
	// The workspace's image, or the shared one it may still run on.
	for _, img := range []string{a.BuildTag(), sandbox.DefaultImage} {
		ref := "ref:" + img
		for k, v := range a.readAgyImages() {
			if v && (k == ref || strings.HasPrefix(k, ref+"|")) {
				return true
			}
		}
	}
	return false
}

// agyAuthCheck is the name of checkAgyAuth's check.
const agyAuthCheck = "antigravity auth"

// checkAgyAuth says how Antigravity sessions authenticate in task
// containers, from login (harnessLogin's): the login variables set where
// atl runs (passed by name, with the agyAuthVars that go with them), else
// the login `atl harness login antigravity` stored, else none (a warning:
// agy asks for a Google login in each task's window). It never shows a
// value.
// Only $GEMINI_API_KEY and $AGY_ADC_AUTH authenticate agy: the variables
// that go with ADC (its project, location and credentials file,
// $GOOGLE_APPLICATION_CREDENTIALS) are passed too, but count only with
// $AGY_ADC_AUTH. With it (Application Default Credentials) it warns: the
// credentials file must be in one of mounts (the read-only [sandbox]
// mounts every task container has), where the task's agent can read it,
// so it should be a dedicated least-privilege service account's key, never
// the user's own ADC (a refresh token for all their Google Cloud access).
func checkAgyAuth(login harnessLogin, mounts []string) Check {
	const name = agyAuthCheck
	vars := agyAuth()
	var names []string
	for _, k := range agyAuthVars {
		if _, ok := vars[k]; ok {
			names = append(names, "$"+k)
		}
	}
	if len(login.env) == 0 {
		var detail string
		if login.stored {
			detail = "from " + login.path + ": stored by `atl harness login antigravity`"
			if on := login.storedOn(); on != "" {
				detail += " on " + on
			}
			detail += ", mounted read-only into task containers (their agent can read it and act as your Google account within its scope)"
		} else {
			detail = "not logged in: run `atl harness login antigravity` (or set $GEMINI_API_KEY); without it agy asks for a Google login " +
				"in each task's window"
		}
		if len(names) > 0 {
			detail += "; " + strings.Join(names, ", ") + " set, which without $AGY_ADC_AUTH do not authenticate agy (passed by name all the same)"
		}
		if !login.stored {
			return warn(name, detail)
		}
		return pass(name, detail)
	}
	detail := "from the environment: " + strings.Join(names, ", ") + " set (passed to Antigravity sessions by name; the task's agent can read them)"
	if vars["AGY_ADC_AUTH"] == "" {
		return pass(name, detail)
	}
	const exposure = "the task's agent can read the credentials file: use a dedicated least-privilege service account's key, " +
		"never your own gcloud ADC (a refresh token for all your Google Cloud access), or $GEMINI_API_KEY instead"
	if creds := vars["GOOGLE_APPLICATION_CREDENTIALS"]; creds != "" && filepath.IsAbs(creds) {
		real := creds
		if r, err := filepath.EvalSymlinks(creds); err == nil {
			real = r
		}
		for _, m := range mounts {
			if real == m || strings.HasPrefix(real, strings.TrimSuffix(m, "/")+"/") {
				return warn(name, detail+"; the ADC file is in the [sandbox] mount "+m+": "+exposure)
			}
		}
	}
	return warn(name, detail+"; ADC needs a credentials file in the task container, which sees none of yours: "+
		"$GOOGLE_APPLICATION_CREDENTIALS must name a file in a [sandbox] mount; "+exposure)
}

// checkClaudeToken says where the token of sandboxed sessions comes from
// (harnessLogin): atl's environment, or the file `atl harness login
// claude` stored it in, with its age. A stored token warns from
// tokenWarnBefore before a year old, and after: it still counts as logged
// in (storedTokenAge). It never shows the value.
func (a *App) checkClaudeToken() Check {
	const name = "claude token"
	l := a.harnessLogin(harness.Claude)
	switch {
	case len(l.env) > 0:
		detail := "from the environment: " + l.envList() + " set (passed to task sessions by name)"
		if _, ok, _ := a.loadToken(); ok {
			detail += "; the token stored by `atl harness login claude` is not used while it is set"
		}
		return pass(name, detail)
	case l.err != nil:
		return fail(name, l.err.Error())
	case !l.stored:
		return fail(name, errNoClaudeAuth.Error())
	}
	days := int(l.age / (24 * time.Hour))
	on := l.storedOn()
	switch {
	case l.expired:
		return warn(name, fmt.Sprintf("the token stored by `atl harness login claude` on %s is %d days old and has probably expired (they last a year): run `atl harness login claude` again", on, days))
	case l.expiring:
		return warn(name, fmt.Sprintf("the token stored by `atl harness login claude` on %s is %d days old and expires by %s (they last a year): run `atl harness login claude` again",
			on, days, l.storedAt.Add(tokenLifetime).Local().Format(time.DateOnly)))
	}
	return pass(name, fmt.Sprintf("from %s: stored by `atl harness login claude` on %s, %d days old (passed to task sessions by name)",
		l.path, on, days))
}

// checkRepoConfigs lists, for each repo in Paths.Repos (its canonical
// clone and its worktrees), the settings of its own config that make atl
// refuse a git command now (see gitx.Hazards): one warning per repo that
// has any. Settings atl overrides on every git it runs (hooks, fsmonitor,
// ssh command, ...) are not listed: they do nothing there.
func (a *App) checkRepoConfigs(ctx context.Context) []Check {
	const name = "repo configs"
	ctx, cancel := context.WithTimeout(ctx, 4*checkTimeout)
	defer cancel()
	repos, err := a.AvailableRepos(ctx)
	if err != nil {
		return []Check{warn(name, err.Error())}
	}
	var checks []Check
	for _, r := range repos {
		dir := a.Paths.RepoPath(r)
		var origin *gitx.Origin
		if p, ok, err := a.loadPin(r); err != nil {
			// Every fetch and push of the repo fails on it.
			checks = append(checks, warn("repo "+r, err.Error()))
		} else if ok {
			origin = &p.Origin // the zero Origin when pinned as having none
			if p.None {
				if now, has, err := gitx.CurrentOrigin(ctx, dir); err == nil && has {
					// Every task base, fetch and push of the repo fails on it.
					checks = append(checks, warn("repo "+r, (&originAppearedError{Name: r, Now: now}).Error()))
				}
			}
		}
		if origin == nil {
			if o, ok, err := gitx.CurrentOrigin(ctx, dir); err == nil && ok {
				origin = &o
			}
		}
		dirs := []string{dir}
		if wts, err := gitx.Worktrees(ctx, dir); err == nil {
			dirs = append(dirs, wts...)
		}
		seen := map[string]bool{}
		var found []string
		for _, d := range dirs {
			hs, err := gitx.Hazards(ctx, d, origin)
			if err != nil {
				if d == dir {
					found = append(found, err.Error())
				}
				continue
			}
			for _, h := range hs {
				s := fmt.Sprintf("%s = %s (%s; blocks %s)", h.Key, h.Value, h.Scope, h.Blocks())
				if h.Scope == "worktree" {
					s = fmt.Sprintf("%s = %s (worktree %s; blocks %s)", h.Key, h.Value, d, h.Blocks())
				}
				if !seen[s] {
					seen[s] = true
					found = append(found, s)
				}
			}
		}
		if len(found) > 0 {
			checks = append(checks, warn("repo "+r, "its own config has what atl refuses to run git with: "+strings.Join(found, "; ")))
		}
	}
	if len(checks) == 0 {
		return []Check{pass(name, fmt.Sprintf("%d repos: nothing atl refuses to run git with", len(repos)))}
	}
	return checks
}

func checkEnvContext() Check {
	const name = "ATL_CONTEXT"
	if err := hook.CheckEnvContext(); err != nil {
		return fail(name, err.Error())
	}
	return pass(name, "fits")
}

func checkTool(ctx context.Context, name string, args []string, ver func(string) Check) Check {
	path, err := exec.LookPath(name)
	if err != nil {
		return fail(name, "not found on PATH")
	}
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.WaitDelay = time.Second
	out, err := cmd.CombinedOutput()
	first := strings.TrimSpace(string(out))
	if i := strings.IndexByte(first, '\n'); i >= 0 {
		first = strings.TrimSpace(first[:i])
	}
	if err != nil {
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		detail := fmt.Sprintf("%s %s: %v", path, strings.Join(args, " "), err)
		if first != "" {
			detail += ": " + first
		}
		return fail(name, detail)
	}
	if ver != nil {
		c := ver(first)
		c.Name = name
		return c
	}
	return pass(name, first)
}

// hostHarnessChecks are the claude and agy tool checks with the sandbox
// off, where sessions run the harnesses found on PATH: one of them is
// enough. A missing agy is no failure; a missing claude is one only
// when agy is missing too (else a warning: the assistant and atl learn
// still need Claude Code).
func hostHarnessChecks(claude, agy Check) (Check, Check) {
	if !agy.OK && agy.Detail == "not found on PATH" {
		agy = pass(agy.Name, "not found on PATH (only Antigravity sessions need it)")
		return claude, agy
	}
	if agy.OK && !claude.OK && claude.Detail == "not found on PATH" {
		claude = warn(claude.Name, "not found on PATH: sessions run Antigravity (agy); the assistant and atl learn need Claude Code")
	}
	return claude, agy
}

var tmuxVersionRE = regexp.MustCompile(`(\d+)\.(\d+)`)

// checkTmuxVersion requires tmux ≥ 3.2 (`tmux -V` prints e.g. "tmux 3.4" or
// "tmux next-3.5"; unparseable versions such as "tmux master" only warn).
func checkTmuxVersion(out string) Check {
	m := tmuxVersionRE.FindStringSubmatch(out)
	if m == nil {
		return warn("", fmt.Sprintf("%s (cannot parse version; need ≥ 3.2)", out))
	}
	major, _ := strconv.Atoi(m[1])
	minor, _ := strconv.Atoi(m[2])
	if major < 3 || (major == 3 && minor < 2) {
		return fail("", fmt.Sprintf("%s is too old; need ≥ 3.2", out))
	}
	return pass("", out)
}

func (a *App) checkTasksDir() Check {
	const name = "tasks dir"
	fi, err := os.Stat(a.Paths.Tasks)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return warn(name, a.Paths.Tasks+" does not exist (created on first `atl new`)")
	case err != nil:
		return fail(name, err.Error())
	case !fi.IsDir():
		return fail(name, a.Paths.Tasks+" is not a directory")
	}
	return pass(name, a.Paths.Tasks)
}

func (a *App) checkReposDir() Check {
	const name = "repos dir"
	where := "repos in the workspace's atelier.toml"
	if a.Paths.Workspace != "" {
		where = "repos in " + filepath.Join(a.Paths.Workspace, workspace.File)
	}
	if a.Paths.Repos == "" {
		return fail(name, "not set (there is no default): set "+where+" (R in the TUI) or $"+workspace.ReposVar+
			" to the directory that holds your git repos; atl refuses to run without it")
	}
	abs, found, err := workspace.ValidateReposDir(a.Paths.Workspace, a.Paths.Repos)
	if err != nil {
		return fail(name, err.Error()+"; fix "+where+" (R in the TUI) or $"+workspace.ReposVar)
	}
	return pass(name, fmt.Sprintf("%s (%d git repos)", abs, len(found)))
}

func (a *App) checkDB(ctx context.Context) Check {
	const name = "database"
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	st, err := store.Open(a.Paths.DB)
	if err != nil {
		return fail(name, err.Error())
	}
	defer st.Close()
	tasks, err := st.ListTasks(ctx)
	if err != nil {
		return fail(name, fmt.Sprintf("%s: %v", a.Paths.DB, err))
	}
	return pass(name, fmt.Sprintf("%s (migrated, %d tasks)", a.Paths.DB, len(tasks)))
}

func (a *App) checkStateDir() Check {
	const name = "hook log"
	log := a.Paths.HookLog()
	if err := a.Paths.EnsureStateDir(); err != nil {
		return fail(name, err.Error())
	}
	f, err := os.OpenFile(log, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		return fail(name, err.Error())
	}
	if err := f.Close(); err != nil {
		return fail(name, err.Error())
	}
	return pass(name, log+" writable")
}

// Level returns "ok", "warn" or "FAIL".
func (c Check) Level() string {
	switch {
	case !c.OK:
		return "FAIL"
	case c.Warn:
		return "warn"
	}
	return "ok"
}

// workspaceChecks are the workspace (name, directory, how it was selected)
// and each of its settings: the value in effect and where it came from (the
// environment, atelier.toml or the default). A context is shown by its
// size.
func workspaceChecks(w *workspace.Applied) []Check {
	checks := []Check{pass("workspace", fmt.Sprintf("%s: %s (from %s)", w.Name, w.Dir, w.By))}
	for _, s := range w.Settings {
		v := s.Value
		if strings.HasSuffix(s.Key, "context") && v != "" {
			v = fmt.Sprintf("%d bytes", len(v))
		}
		detail := fmt.Sprintf("$%s = %s (%s)", s.Var, v, s.Source)
		if s.Value == "" {
			detail = "$" + s.Var + " unset"
		}
		if s.Key == "git_config" && s.Value != "" {
			if fi, err := os.Stat(s.Value); err != nil || !fi.Mode().IsRegular() {
				checks = append(checks, warn(s.Key, detail+": no such file, so git has no global config: "+
					"no user.name or user.email for commits, and task containers get no GIT_AUTHOR_* or GIT_COMMITTER_*"))
				continue
			}
		}
		checks = append(checks, pass(s.Key, detail))
	}
	return checks
}

// checkTmuxServer says which config atl's tmux server starts with: the one
// atl generates (Paths.TmuxConf) for a server of its own, the user's for
// tmux's default server. A running server of atl's own that was started
// without it (by an older atl, or by hand) keeps its options until it
// restarts: a warning.
func (a *App) checkTmuxServer(ctx context.Context) []Check {
	const name = "tmux server"
	c := a.Tmux
	if c == nil {
		return nil
	}
	if !c.OwnServer() {
		what := "tmux's default server (tmux_socket = \"default\")"
		if c.Socket == "" {
			what = "the server tmux picks ($TMUX's, else the default one)"
		}
		return []Check{pass(name, what+": it runs with your own tmux config, not atl's")}
	}
	sock, conf := "-L "+c.Socket, c.Config()
	if conf == "" {
		return []Check{warn(name, sock+": atl could not write "+a.Paths.TmuxConf()+", so tmux starts it with your own config")}
	}
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	files, running, err := c.ConfigFiles(ctx)
	switch {
	case errors.Is(err, exec.ErrNotFound):
		return nil // the tmux check says so
	case err != nil:
		return []Check{warn(name, sock+": cannot tell which config it runs with: "+err.Error())}
	case !running:
		return []Check{pass(name, sock+", not running: atl starts it with "+conf)}
	case tmux.ConfigListed(files, conf):
		return []Check{pass(name, sock+", running with "+conf)}
	}
	return []Check{warn(name, sock+" runs without "+conf+" (started before atl wrote it, or by hand): "+
		"atl's tmux settings (no status bar, mouse, Ctrl-q to return to atl) apply once it restarts, after its last session has ended")}
}

// checkAtlBinary checks that the atl binary task containers get is a
// static Linux one, on a host other than Linux the same build as atl (see
// checkContainerBin).
func (a *App) checkAtlBinary(ctx context.Context) Check {
	const name = "atl binary"
	host, bin := a.AtlBin, a.containerBin()
	if host == "" {
		var err error
		if host, err = atlBinary(); err != nil {
			return fail(name, err.Error())
		}
		bin = sandbox.ContainerBin(host)
	}
	if err := a.checkContainerBin(bin, host, a.daemonArch(ctx)); err != nil {
		return fail(name, err.Error())
	}
	if sandbox.Companion {
		return pass(name, bin+": a static Linux build of "+host+" (copied into each task's container)")
	}
	return pass(name, bin+": a static Linux binary (copied into each task's container)")
}

// checkDockerLeftovers lists what the backlog and closed tasks of this
// workspace still have on Docker (sandbox.Tagged, by their Docker tag):
// such a task runs nothing there, so it is left over (Docker did not answer
// when the task moved, or an older atl closed it). A backlog task with live
// sessions (an older atl let one run) is in use, not left over: a session
// start or a restart moves it to active.
func (a *App) checkDockerLeftovers(ctx context.Context) Check {
	const name = "docker leftovers"
	tasks, err := a.idleParkedAndClosed(ctx)
	if err != nil {
		return warn(name, fmt.Sprintf("cannot read this workspace's tasks: %v", err))
	}
	tagged, err := sandbox.Tagged(ctx, a.docker())
	if err != nil {
		return warn(name, fmt.Sprintf("cannot list what carries a task's Docker tag: %v", err))
	}
	var left []string
	for i := range tasks {
		t := &tasks[i]
		id := a.sandboxID(t)
		if what, ok := tagged[id]; ok {
			left = append(left, fmt.Sprintf("%s (%s): %s with the task's Docker tag %s=%s", t.Slug, t.Status, what, sandbox.LabelTask, id))
		}
	}
	if len(left) == 0 {
		return pass(name, "no backlog or closed task has anything on Docker")
	}
	return warn(name, strings.Join(left, "; ")+"; docker ps -a, network ls, volume ls and image ls with --filter label=<the tag> list them, to remove")
}

// idleParkedAndClosed returns, read read-only, the closed tasks and the
// backlog tasks with no live session.
func (a *App) idleParkedAndClosed(ctx context.Context) ([]model.Task, error) {
	st, err := store.OpenReadOnly(a.Paths.DB, readOnlyBusy)
	if err != nil {
		return nil, err
	}
	defer st.Close()
	tasks, err := st.ListTasks(ctx, model.StatusBacklog, model.StatusDone, model.StatusCancelled)
	if err != nil {
		return nil, err
	}
	ids := make([]int64, len(tasks))
	for i, t := range tasks {
		ids[i] = t.ID
	}
	sessions, err := st.ListSessionsByTask(ctx, ids)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(tasks, func(t model.Task) bool {
		return slices.ContainsFunc(sessions[t.ID], func(s model.Session) bool { return s.State.Live() })
	}), nil
}
