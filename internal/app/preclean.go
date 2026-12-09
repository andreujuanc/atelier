package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/andreujuanc/atelier/internal/gen"
	"github.com/andreujuanc/atelier/internal/harness"
	"github.com/andreujuanc/atelier/internal/learn"
	"github.com/andreujuanc/atelier/internal/nofollow"
	"github.com/andreujuanc/atelier/internal/sandbox"
	"github.com/andreujuanc/atelier/internal/store"
)

// What became of a task in a pre-clean (PrecleanTask.Status).
const (
	PrecleanCached = "cached" // the stored result was for the same input, prompt, model and effort
	PrecleanRan    = "ran"
	PrecleanFailed = "failed"
	PrecleanEmpty  = "empty" // nothing a preference can come from (learn.HasInput): no call
)

// PrecleanTask is one task's pre-clean.
type PrecleanTask struct {
	TaskExtract
	Status      string
	Occurrences []learn.Occurrence // kept (learn.Check); also from the cache
	Dropped     map[string]int     // by reason (learn.Drop*); a run only
	CostUSD     float64            // of this run's call (also when it failed after the model ran)
	Err         error              // why it failed
}

// precleanTimeout bounds one pre-clean call.
var precleanTimeout = 5 * time.Minute

// learnLockWait bounds how long Preclean waits for another atl learn of
// the workspace (the learner's container is one per workspace).
var learnLockWait = 2 * time.Second

// maxPrecleanOutput bounds what a pre-clean call may print on stdout;
// maxPrecleanStderr what is kept of its stderr.
const (
	maxPrecleanOutput = 8 << 20
	maxPrecleanStderr = 64 << 10
)

// Preclean runs the pre-clean (docs/learning.md, "1b. Pre-clean") of task
// ref, or of every task when ref is "": each task's extract
// (LearnExtracts) goes to one call of the analysis agent (agent, else as
// LearnAgent chooses; learn.Learner.PrecleanCall), unless the stored
// digest is for the same cache key (learn.Learner.CacheKey: cached) or
// the extract has nothing to read (empty). The calls run in the learner
// (startLearner), at most Config.Parallelism at a time, each within
// precleanTimeout; their occurrences are checked (learn.Check) and stored
// with the cost. A call that fails stores nothing, and the digest a task
// had goes when its call fails or it has nothing to read any more. The
// learner is started only when a task needs a call, and removed before
// Preclean returns, also when ctx is cancelled. Runs in a workspace are
// serialised (state/learn.lock).
func (a *App) Preclean(ctx context.Context, ref, agent string) ([]PrecleanTask, error) {
	unlock, err := a.lockLearn(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	ls, err := a.newLearnerSession(ctx, agent)
	if err != nil {
		return nil, err
	}
	defer ls.close()
	return a.preclean(ctx, ref, ls)
}

// learnLearner is the analysis agent of a run (LearnAgent, explicit from
// atl learn --agent) with the workspace's [learn] settings for it.
func (a *App) learnLearner(ctx context.Context, explicit string) (learn.Learner, error) {
	agent, err := a.LearnAgent(ctx, explicit)
	if err != nil {
		return learn.Learner{}, fmt.Errorf("learn: %w", err)
	}
	return a.LearnConfig().Learner(agent), nil
}

// newLearnerSession readies the learner of a run with the analysis agent
// explicit chooses (learnLearner); nothing starts yet.
func (a *App) newLearnerSession(ctx context.Context, explicit string) (*learnerSession, error) {
	l, err := a.learnLearner(ctx, explicit)
	if err != nil {
		return nil, err
	}
	return &learnerSession{a: a, ctx: ctx, learner: l}, nil
}

// lockLearn takes the workspace's learn lock (state/learn.lock), waiting
// at most learnLockWait; atl learn runs only where atelier runs.
func (a *App) lockLearn(ctx context.Context) (func(), error) {
	if err := outsideSandbox("run atl learn"); err != nil {
		return nil, err
	}
	if err := a.Paths.EnsureStateDir(); err != nil {
		return nil, err
	}
	return lockFile(ctx, a.learnLock(), syscall.LOCK_EX, learnLockWait, "another atl learn runs in this workspace")
}

// learnerSession starts the learner (startLearner) when a call first
// needs it and keeps it for the rest of the run: pre-clean and Analyse
// share it, and its analysis agent (learner). close removes it.
type learnerSession struct {
	a       *App
	ctx     context.Context
	learner learn.Learner
	started bool
	run     learnerRun
	stop    func()
	err     error
}

// get returns how to run a call in the learner, starting it the first
// time; a learner that failed to start fails every get.
func (s *learnerSession) get() (learnerRun, error) {
	if !s.started {
		s.started = true
		s.run, s.stop, s.err = s.a.startLearner(s.ctx, s.learner.Agent)
		if s.err != nil {
			s.err = fmt.Errorf("learn: %w", s.err)
		}
	}
	return s.run, s.err
}

func (s *learnerSession) close() {
	if s.stop != nil {
		s.stop()
		s.stop = nil
	}
}

// preclean is Preclean under the learn lock, with ls's learner.
func (a *App) preclean(ctx context.Context, ref string, ls *learnerSession) ([]PrecleanTask, error) {
	exs, err := a.LearnExtracts(ctx, ref)
	if err != nil {
		return nil, err
	}
	cfg, l := a.LearnConfig(), ls.learner
	out := make([]PrecleanTask, len(exs))
	var todo []int
	for i, ex := range exs {
		pt := &out[i]
		pt.TaskExtract = ex
		if !learn.HasInput(ex.Extract) {
			pt.Status, pt.Occurrences = PrecleanEmpty, []learn.Occurrence{}
			if err := a.Store.DeleteLearnDigest(ctx, ex.TaskID); err != nil {
				return nil, err
			}
			continue
		}
		occ, ok, err := a.currentDigest(ctx, ex, l)
		if err != nil {
			return nil, err
		}
		if ok {
			pt.Status, pt.Occurrences = PrecleanCached, occ
			continue
		}
		todo = append(todo, i)
	}
	if len(todo) == 0 {
		return out, nil
	}
	fmt.Fprintf(a.out(), "learn: pre-clean of %d task(s) with %s (effort %s), %d at a time\n",
		len(todo), l.ModelName(l.PrecleanModel), l.PrecleanEffort, cfg.Parallelism)
	run, err := ls.get()
	if err != nil {
		return nil, err
	}
	call := l.PrecleanCall()
	sem := make(chan struct{}, max(cfg.Parallelism, 1))
	var wg sync.WaitGroup
	for _, i := range todo {
		wg.Add(1)
		sem <- struct{}{}
		go func(pt *PrecleanTask) {
			defer wg.Done()
			defer func() { <-sem }()
			a.precleanTask(ctx, run, call, l, pt)
		}(&out[i])
	}
	wg.Wait()
	return out, nil
}

// precleanTask runs pt's pre-clean call and stores its result.
func (a *App) precleanTask(ctx context.Context, run learnerRun, call learn.Call, l learn.Learner, pt *PrecleanTask) {
	fail := func(err error) {
		pt.Status, pt.Err = PrecleanFailed, err
		// What it had is for another input, prompt, model or effort.
		if derr := a.Store.DeleteLearnDigest(context.WithoutCancel(ctx), pt.TaskID); derr != nil {
			a.warnf("learn: task %s: drop its old pre-clean: %v", pt.Task.Slug, derr)
		}
	}
	var res learn.PrecleanResult
	if err := learnerCall(ctx, run, call.Argv, call.Stdin(learn.PrecleanInput(pt.Extract)), func(stdout []byte) (err error) {
		res, err = call.ParsePreclean(stdout)
		pt.CostUSD = res.CostUSD
		return err
	}); err != nil {
		fail(err)
		return
	}
	pt.Occurrences, pt.Dropped = learn.Check(pt.Extract, res.Occurrences)
	occ, err := json.Marshal(pt.Occurrences)
	if err != nil {
		fail(err)
		return
	}
	if err := a.Store.PutLearnDigest(ctx, store.LearnDigest{
		TaskID: pt.TaskID, InputHash: pt.InputHash, CacheKey: l.CacheKey(pt.InputHash),
		OccurrencesJSON: string(occ), CreatedAt: a.now(), CostUSD: res.CostUSD,
	}); err != nil {
		fail(fmt.Errorf("store the result: %w", err))
		return
	}
	pt.Status = PrecleanRan
}

// learnerCall runs the learner call argv (run) with stdin within
// precleanTimeout and reads its stdout with parse, which keeps what it
// needs. The error is ctx's when ctx ended; a timeout; parse's
// *learn.ResultError (the result said it was an error, "claude: …",
// "agy: …"); else the call's failure with the end of its stderr, or
// parse's error.
func learnerCall(ctx context.Context, run learnerRun, argv []string, stdin []byte, parse func(stdout []byte) error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	cctx, cancel := context.WithTimeout(ctx, precleanTimeout)
	defer cancel()
	start := time.Now()
	stdout, stderr, runErr := run(cctx, argv, stdin)
	switch {
	case ctx.Err() != nil:
		return ctx.Err()
	case errors.Is(cctx.Err(), context.DeadlineExceeded), innerTimeout(runErr, time.Since(start)):
		return fmt.Errorf("timed out after %s", precleanTimeout)
	}
	if err := parse(stdout); err != nil {
		if runErr != nil && !errors.As(err, new(*learn.ResultError)) {
			err = runFailure(runErr, stderr)
		}
		return err
	}
	if runErr != nil {
		return runFailure(runErr, stderr)
	}
	return nil
}

// currentDigest returns the occurrences of ex's task's stored pre-clean
// if it is current: made from this extract with this prompt, model and
// effort of the analysis agent l (learn.Learner.CacheKey). ok is false
// when there is none such.
func (a *App) currentDigest(ctx context.Context, ex TaskExtract, l learn.Learner) (occ []learn.Occurrence, ok bool, err error) {
	d, ok, err := a.Store.GetLearnDigest(ctx, ex.TaskID)
	if err != nil || !ok || d.CacheKey != l.CacheKey(ex.InputHash) {
		return nil, false, err
	}
	if err := json.Unmarshal([]byte(d.OccurrencesJSON), &occ); err != nil {
		return nil, false, nil
	}
	if occ == nil {
		occ = []learn.Occurrence{}
	}
	return occ, true, nil
}

// LearnDigests returns, by task id, the occurrences of the current
// pre-cleans (currentDigest) of task ref, or of every task when ref is "":
// what Analyse reads. A task whose pre-clean is missing or stale (its
// input, the prompt, the agent, model or effort changed since) is left
// out; Preclean makes it current. The analysis agent is agent if not "",
// else LearnAgent's.
func (a *App) LearnDigests(ctx context.Context, ref, agent string) (map[int64][]learn.Occurrence, error) {
	exs, err := a.LearnExtracts(ctx, ref)
	if err != nil {
		return nil, err
	}
	l, err := a.learnLearner(ctx, agent)
	if err != nil {
		return nil, err
	}
	out := map[int64][]learn.Occurrence{}
	for _, ex := range exs {
		if !learn.HasInput(ex.Extract) {
			continue
		}
		occ, ok, err := a.currentDigest(ctx, ex, l)
		if err != nil {
			return nil, err
		}
		if ok {
			out[ex.TaskID] = occ
		}
	}
	return out, nil
}

// runFailure is a failed call's error with the last line of its stderr.
func runFailure(err error, stderr []byte) error {
	lines := strings.Split(strings.TrimSpace(string(stderr)), "\n")
	if last := strings.TrimSpace(lines[len(lines)-1]); last != "" {
		if len(last) > 300 {
			last = strings.ToValidUTF8(last[:300], "") + "…"
		}
		return fmt.Errorf("%v: %s", err, last)
	}
	return err
}

// learnLock serialises atl learn runs of the workspace: in the state dir,
// which no container sees.
func (a *App) learnLock() string { return filepath.Join(a.Paths.StateDir, "learn.lock") }

// learnerRun runs the learner command argv (claude, agy) in the learner
// with stdin and returns its stdout (at most maxPrecleanOutput) and the
// end of its stderr.
type learnerRun func(ctx context.Context, argv []string, stdin []byte) (stdout, stderr []byte, err error)

// errNoAgyLearnAuth is what starting a sandboxed learner of Antigravity
// without a login says.
var errNoAgyLearnAuth = errors.New("atl learn's analysis agent is Antigravity, which runs in atl learn's container and needs " +
	"an Antigravity login there: run `atl harness login antigravity` (or set GEMINI_API_KEY where atl runs; " +
	"AGY_ADC_AUTH does not reach atl learn's container)")

// learnerAuth returns the variables that authenticate agent's calls in the
// learner's container, which each call gets by name: Claude Code's token
// (sandboxAuth), or agy's $GEMINI_API_KEY, which may be unset when `atl
// token --agent antigravity` stored a login (mounted read-only, see
// learnerSpec); with neither, errNoAgyLearnAuth. Application Default
// Credentials ($AGY_ADC_AUTH and the variables that go with it) are no
// learner login and are not passed: they need a credentials file, which
// task containers get from the [sandbox] mounts, and the learner mounts
// none of those.
func (a *App) learnerAuth(agent harness.Name) (map[string]string, error) {
	if agent != harness.Antigravity {
		return a.sandboxAuth()
	}
	vars := map[string]string{}
	if key := os.Getenv("GEMINI_API_KEY"); key != "" {
		vars["GEMINI_API_KEY"] = key
	}
	if a.agyAuthToken() == "" && len(vars) == 0 {
		return nil, errNoAgyLearnAuth
	}
	return vars, nil
}

// startLearner readies where agent's learner calls run (agent, the
// analysis agent: Claude Code or Antigravity) and returns how to run one
// there and how to tear it down (stop, which ignores ctx's end).
//
// With the sandbox on, that is the learner's container (learnerSpec),
// made for this run (one left by a run that died is removed first), its
// agent's config dir with none of the user's setup (seedLearnerClaudeDir,
// seedLearnerAgyDir), and removed by stop (looked for once more after an
// interrupt); each call runs there under timeout(1)
// (learnerTimeoutArgv). It needs Docker, the task image (never pulled;
// with agy in it for Antigravity) and the agent's login (learnerAuth),
// whose variables each call gets by name (docker exec -e). With the
// sandbox off ($ATL_SANDBOX=off), as the assistant there: the agent from
// the host, with the user's config (Claude's, ~/.gemini), in a new empty
// dir that stop removes. agent is a harness (learn.Config.Learner makes it
// Claude Code or Antigravity).
func (a *App) startLearner(ctx context.Context, agent harness.Name) (learnerRun, func(), error) {
	bin := harness.MustGet(agent).Binary()
	if a.Sandbox == nil {
		if _, err := exec.LookPath(bin); err != nil {
			return nil, nil, fmt.Errorf("%s is not on PATH", bin)
		}
		dir, err := os.MkdirTemp("", "atl-learn-")
		if err != nil {
			return nil, nil, err
		}
		run := func(ctx context.Context, argv []string, stdin []byte) ([]byte, []byte, error) {
			return runPiped(ctx, argv, dir, nil, stdin)
		}
		return run, func() { os.RemoveAll(dir) }, nil
	}
	if _, err := a.checkDocker(ctx); err != nil {
		return nil, nil, err
	}
	auth, err := a.learnerAuth(agent)
	if err != nil {
		return nil, nil, err
	}
	if err := a.removeLearnerContainer(ctx); err != nil {
		return nil, nil, fmt.Errorf("remove the learner's container of an earlier run: %w", err)
	}
	stop := func() {
		err := a.removeLearnerContainer(ctx)
		if ctx.Err() != nil {
			// Interrupted: a docker run ended meanwhile may still have
			// made the container; look for it once more.
			time.Sleep(learnerRetryWait)
			err = errors.Join(err, a.removeLearnerContainer(ctx))
		}
		if err != nil {
			a.warnf("learn: remove the learner's container %s: %v", sandbox.ContainerName(a.learnerID()), err)
		}
	}
	spec, err := a.learnerSpec(ctx, agent)
	if err != nil {
		return nil, nil, err
	}
	fresh := func() error {
		if missing, err := sandbox.ImageMissing(ctx, a.docker(), spec.Image); err == nil && missing {
			return unpulledImageMissing(spec.Image, "atl learn")
		}
		if agent == harness.Antigravity {
			return a.seedLearnerAgyDir(a.Paths.LearnerAgyDir())
		}
		return a.seedLearnerClaudeDir(a.Paths.LearnerClaudeDir(), spec.Workdir)
	}
	container, _, err := sandbox.Ensure(ctx, a.docker(), spec, nil, fresh)
	if err != nil {
		stop()
		if errors.Is(err, sandbox.ErrNotAgent) {
			return nil, nil, err
		}
		if missing, ierr := sandbox.ImageMissing(ctx, a.docker(), spec.Image); ierr == nil && missing {
			return nil, nil, unpulledImageMissing(spec.Image, "atl learn")
		}
		return nil, nil, fmt.Errorf("the learner's container (image %s): %w", spec.Image, err)
	}
	if agent == harness.Antigravity {
		// The image is there (the container is): asking it pulls nothing.
		has, err := a.imageHasAgy(ctx, spec.Image, "")
		if err == nil && !has {
			err = fmt.Errorf("the task image %s has no agy: add it (`%s image build --agents %s`) or choose Claude Code with --agent claude",
				spec.Image, a.AtlCommand(), HarnessList([]harness.Name{harness.Claude, harness.Antigravity}))
		}
		if err != nil {
			stop()
			return nil, nil, err
		}
	}
	keys := make([]string, 0, len(auth))
	env := os.Environ()
	for k, v := range auth {
		keys = append(keys, k)
		env = append(env, k+"="+v)
	}
	sort.Strings(keys)
	run := func(ctx context.Context, argv []string, stdin []byte) ([]byte, []byte, error) {
		return runPiped(ctx, sandbox.PipeExecArgv(container, keys, learnerTimeoutArgv(argv)), "", env, stdin)
	}
	return run, stop, nil
}

// learnerRetryWait is how long an interrupted run waits before it looks
// for its container once more (see startLearner).
var learnerRetryWait = 2 * time.Second

// learnerLimit is how long timeout(1) lets a call run in the learner's
// container: 10 s less than precleanTimeout, at least 1 s.
func learnerLimit() time.Duration {
	return max((precleanTimeout - 10*time.Second).Truncate(time.Second), time.Second)
}

// innerTimeout reports whether a call that failed with err after
// elapsed was ended by timeout(1) in the container (learnerTimeoutArgv):
// it ran past learnerLimit, or ended with timeout's status (124, or
// 137 or 143 for KILL or TERM) within a second of it.
func innerTimeout(err error, elapsed time.Duration) bool {
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		return false
	}
	limit := learnerLimit()
	switch ee.ExitCode() {
	case 124, 137, 143:
		return elapsed >= limit-time.Second
	}
	return elapsed >= limit
}

// learnerTimeoutArgv wraps argv, run in the learner's container, in
// timeout(1) where the image has it: ended (TERM, KILL 10 s later) 10 s
// before precleanTimeout (at least 1 s), so a call atl gives up on does
// not run on in the container, spending, next to the next one. Without
// timeout(1), argv runs as it is (the container goes at the run's end).
func learnerTimeoutArgv(argv []string) []string {
	secs := int(learnerLimit() / time.Second)
	return append([]string{"sh", "-c", learnerTimeoutScript, strconv.Itoa(secs)}, argv...)
}

// learnerTimeoutScript runs "$@" under timeout(1) for $0 seconds, if the
// image has timeout(1) (plain seconds: GNU and busybox read them alike).
const learnerTimeoutScript = `if command -v timeout > /dev/null 2>&1; then exec timeout -k 10 "$0" "$@"; fi; exec "$@"`

// learnerWorkdir is the learner's working directory in its container: an
// empty one docker makes, no mount.
const learnerWorkdir = "/tmp/atl-learner"

// learnerID names the learner's sandbox (sandbox.LearnerID).
func (a *App) learnerID() string { return sandbox.LearnerID(a.Paths.LearnerClaudeDir()) }

// learnerSpec describes the learner's container for agent: from the
// workspace's task image (WorkspaceImage; never a project's), never
// pulled. It mounts its agent's own config dir and nothing else: for Claude Code Paths.LearnerClaudeDir, as
// $CLAUDE_CONFIG_DIR; for Antigravity Paths.LearnerAgyDir at ~/.gemini,
// with the token file of the login `atl harness login antigravity` stored,
// if any, read-only on top (as a task container has it, see
// sandboxSpecFor). Either gets its Harness.ContainerEnv (agy's settings
// for a container).
// No task dir, repo, run dir (no gate, no atl binary, no Docker), other
// part of the workspace, nor $ATL_SANDBOX_MOUNTS. It works in
// learnerWorkdir, an empty dir. What it reads comes on stdin, what it says
// goes to stdout.
func (a *App) learnerSpec(ctx context.Context, agent harness.Name) (sandbox.Spec, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return sandbox.Spec{}, err
	}
	img, err := a.sandboxImage(ctx)
	if err != nil {
		return sandbox.Spec{}, err
	}
	id := a.learnerID()
	spec := sandbox.Spec{
		ID:      id,
		Image:   img,
		User:    sandboxUser(),
		Workdir: learnerWorkdir,
		NoPull:  true,
		Env: map[string]string{
			"HOME":        home,
			sandbox.InEnv: id,
		},
	}
	if agent == harness.Antigravity {
		agy := a.Paths.LearnerAgyDir()
		if err := os.MkdirAll(agy, 0o700); err != nil {
			return sandbox.Spec{}, err
		}
		gemini := filepath.Join(home, ".gemini")
		spec.Mounts = []sandbox.Mount{{Src: agy, Dst: gemini}}
		// seedLearnerAgyDir makes the file it is mounted on.
		if tok := a.agyAuthToken(); tok != "" {
			spec.Mounts = append(spec.Mounts, sandbox.Mount{Src: tok, Dst: filepath.Join(gemini, filepath.FromSlash(agyTokenRel)), RO: true})
		}
	} else {
		claude := a.Paths.LearnerClaudeDir()
		if err := os.MkdirAll(claude, 0o700); err != nil {
			return sandbox.Spec{}, err
		}
		spec.Env["CLAUDE_CONFIG_DIR"] = claude
		spec.Mounts = []sandbox.Mount{{Src: claude, Dst: claude}}
	}
	for k, v := range harness.MustGet(agent).ContainerEnv() {
		spec.Env[k] = v
	}
	for _, k := range []string{"LANG", "LC_ALL", "TZ"} {
		if v := os.Getenv(k); v != "" {
			spec.Env[k] = v
		}
	}
	return spec, nil
}

// seedLearnerAgyDir prepares the agy config dir dir of atl learn's
// container (see startLearner) afresh: none of the user's setup (their
// settings, rules, MCP servers, plugins would act on the learner's
// calls) and nothing of an earlier run. Only settings that trust the
// learner's working dir (and pick the Gemini provider while
// $GEMINI_API_KEY is passed), the first-run screens marked done, copies
// of the project files of the login `atl token` stored (seedAgyProject)
// and, with that login, the empty file its token is mounted on
// (prepareAgyTokenMount).
func (a *App) seedLearnerAgyDir(dir string) error {
	if err := os.RemoveAll(dir); err != nil {
		return fmt.Errorf("the learner: %w", err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	d, err := nofollow.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	settings := map[string]any{"trustedWorkspaces": []any{learnerWorkdir}}
	if os.Getenv("GEMINI_API_KEY") != "" {
		settings["modelProvider"] = "gemini"
	}
	data, err := gen.EncodeJSON(settings)
	if err != nil {
		return err
	}
	if err := d.MkdirAll(path.Dir(agyOnboardRel), 0o700); err != nil {
		return fmt.Errorf("the learner: Antigravity config dir: %w", err)
	}
	if err := d.WriteFile(agySettingsRel, data, 0o600); err != nil {
		return fmt.Errorf("the learner: Antigravity settings: %w", err)
	}
	if err := d.WriteFile(agyOnboardRel, []byte(agyOnboarding), 0o600); err != nil {
		return fmt.Errorf("the learner: Antigravity onboarding: %w", err)
	}
	if err := a.seedAgyProject(d); err != nil {
		return fmt.Errorf("the learner: copy the project files of Antigravity's login: %w", err)
	}
	if a.agyAuthToken() != "" {
		if err := prepareAgyTokenMount(dir); err != nil {
			return fmt.Errorf("the learner: Antigravity config dir: %w", err)
		}
	}
	return nil
}

// removeLearnerContainer removes the learner's container (only atl's own,
// see sandbox.Agent); one that is not there is fine. It runs on even when
// ctx has ended (an interrupted atl learn).
func (a *App) removeLearnerContainer(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	c, err := sandbox.Agent(ctx, a.docker(), a.learnerID())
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

// runPiped runs argv in dir ("" for atl's) with env (nil for atl's), stdin
// as its input, and returns its stdout (an error past maxPrecleanOutput)
// and the last maxPrecleanStderr bytes of its stderr. ctx's end kills it.
func runPiped(ctx context.Context, argv []string, dir string, env []string, stdin []byte) ([]byte, []byte, error) {
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Dir, cmd.Env = dir, env
	cmd.Stdin = bytes.NewReader(stdin)
	stdout := &capWriter{max: maxPrecleanOutput}
	stderr := &tailWriter{max: maxPrecleanStderr}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	cmd.WaitDelay = 5 * time.Second
	err := cmd.Run()
	if err == nil && stdout.over {
		err = fmt.Errorf("more than %d bytes of output", maxPrecleanOutput)
	}
	return stdout.buf.Bytes(), stderr.buf, err
}

// capWriter keeps the first max bytes written to it and notes more.
type capWriter struct {
	buf  bytes.Buffer
	max  int
	over bool
}

func (w *capWriter) Write(p []byte) (int, error) {
	if room := w.max - w.buf.Len(); len(p) > room {
		w.buf.Write(p[:max(room, 0)])
		w.over = true
		return len(p), nil
	}
	return w.buf.Write(p)
}

// tailWriter keeps the last max bytes written to it.
type tailWriter struct {
	buf []byte
	max int
}

func (w *tailWriter) Write(p []byte) (int, error) {
	w.buf = append(w.buf, p...)
	if len(w.buf) > w.max {
		w.buf = append([]byte(nil), w.buf[len(w.buf)-w.max:]...)
	}
	return len(p), nil
}
