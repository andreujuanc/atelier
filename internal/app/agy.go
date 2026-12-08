package app

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/andreujuanc/atelier/internal/gen"
	"github.com/andreujuanc/atelier/internal/harness"
	"github.com/andreujuanc/atelier/internal/model"
	"github.com/andreujuanc/atelier/internal/nofollow"
)

// Antigravity (agy) keeps its settings, login and conversations in
// ~/.gemini (only $HOME moves it). A sandboxed task's agy gets its own:
// Paths.AgyDir, mounted at the container user's ~/.gemini when the task
// image has agy (imageHasAgy), seeded before each launch (seedAgyDir), with
// the login `atl token` stored mounted read-only on top (agyauth.go), and
// emptied but for its conversation logs when the task closes (pruneAgyDir).
// With the sandbox off agy uses the user's own, which atl does not touch.
// See docs/harness.md.

// agyAuthVars are the variables that authenticate agy in a task container
// (its Harness.AuthEnv), passed by name like claudeAuthVars: a Gemini API
// key, or Google Application Default Credentials with what goes with them.
// With neither $GEMINI_API_KEY nor $AGY_ADC_AUTH (its Harness.LoginEnv),
// agy uses the login `atl harness login antigravity` stored (mounted
// read-only), else asks for a Google login in its window, once per task
// (each task has its own config dir).
var agyAuthVars = harness.MustGet(harness.Antigravity).AuthEnv()

// agyOnboarding is agy's record of its first-run screens, all done: the
// enterprise ones too, which agy otherwise shows (its color scheme first)
// with a login of a Google Cloud project.
const agyOnboarding = `{"consumerOnboardingComplete":true,"enterpriseOnboardingComplete":true,"onboardingComplete":true}` + "\n"

// agyOnboardingOld is the record atl seeded before, the enterprise
// screens not done: seedAgyDir replaces it with agyOnboarding.
const agyOnboardingOld = `{"consumerOnboardingComplete":true,"enterpriseOnboardingComplete":false,"onboardingComplete":true}` + "\n"

// Where agy keeps things, relative to its config dir (~/.gemini).
const (
	agySettingsRel = "antigravity-cli/settings.json"
	agyOnboardRel  = "antigravity-cli/cache/onboarding.json"
	agyBrainRel    = "antigravity-cli/brain"
	// agyConversationsRel holds agy's conversations, <id>.db each.
	agyConversationsRel = "antigravity-cli/conversations"
	maxAgySettings      = 4 << 20
	// agyProviderMark, in a task's own config dir, records that atl set
	// "modelProvider" in its settings (for $GEMINI_API_KEY): atl then
	// takes it out again once the key is gone. agy's settings are read
	// strictly, so the mark is a file of its own, not a key there.
	agyProviderMark = ".atl-model-provider"
)

// agyEndScript runs, in a session's window (in the task container when
// sandboxed), agy as "$@" (after the atl binary, $1), then exits with its
// status. When agy exits 0 (the user quit it: /quit, ctrl-c twice) it
// first reports the session's end to atl as atl's own hook event
// `atl hook --harness antigravity SessionEnd` (agy has no such hook): the
// session is then ended, not resumed by atl open, atl resume or a restart.
// agy killed, crashed or gone with its window (non-zero, a signal) leaves
// no end: crash recovery marks the session stopped (resumable). The
// session is the window's own ($ATL_SESSION, $ATL_LAUNCH: see
// hook.envLaunch), so the input names no conversation. INT and QUIT get a
// handler (not ignored: agy inherits the default) so that the script waits
// for agy, whose terminal they come from. agy runs as the script's child
// (not exec'd: the script goes on after it) with ATL_AGY_WRAPPER_PID set to
// the script's pid (hook.AgyWrapperEnv): its hooks tell by it the window's
// agy from one a tool of it runs (hook.agyNested).
const agyEndScript = `atl=$1
shift
trap : INT QUIT
ATL_AGY_WRAPPER_PID=$$
export ATL_AGY_WRAPPER_PID
"$@"
rc=$?
if [ "$rc" -eq 0 ]; then
	printf '%s\n' '{"hookEventName":"SessionEnd"}' | "$atl" hook --harness antigravity SessionEnd > /dev/null 2>&1
fi
exit "$rc"`

// agyEnd is $0 of agyEndScript.
const agyEnd = "atl-agy"

// agyEndArgv wraps agy's command line argv in agyEndScript, with atl the
// atl binary of the hooks (App.hookBin).
func agyEndArgv(atl string, argv []string) []string {
	return append([]string{"/bin/sh", "-c", agyEndScript, agyEnd, atl}, argv...)
}

// agyAuth returns the agyAuthVars set in atl's environment.
func agyAuth() map[string]string {
	vars := map[string]string{}
	for _, k := range agyAuthVars {
		if v := os.Getenv(k); v != "" {
			vars[k] = v
		}
	}
	return vars
}

// agyLoginSet reports whether vars (agyAuth's) has one of agy's
// Harness.LoginEnv, which logs it in on its own: unlike the variables that
// count only with $AGY_ADC_AUTH.
func agyLoginSet(vars map[string]string) bool {
	return slices.ContainsFunc(harness.MustGet(harness.Antigravity).LoginEnv(), func(k string) bool { return vars[k] != "" })
}

// agyConfigDirFor is the agy config dir the task's sessions use: the
// task's own with the sandbox on, else the user's ~/.gemini ("" if there
// is no home directory).
func (a *App) agyConfigDirFor(t *model.Task) string {
	if a.Sandbox != nil {
		return a.Paths.AgyDir(t.Slug)
	}
	return userAgyDir()
}

// userAgyDir is the user's agy config dir, ~/.gemini ("" if there is no
// home directory).
func userAgyDir() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".gemini")
}

// prepareAgy writes what an Antigravity window of t needs in the task dir
// (.agents/hooks.json) and in its config dir (seedAgyDir).
func (a *App) prepareAgy(t *model.Task) error {
	if err := gen.WriteAgyHooks(a.Paths.TaskDir(t.Slug), a.hookBin()); err != nil {
		return err
	}
	return a.seedAgyDir(t)
}

// seedAgyDir prepares agy's config dir for a window of t. With the sandbox
// on, the task's own (Paths.AgyDir): the user's settings copied from their
// ~/.gemini (userAgySettings: only the allow-listed keys of how agy looks
// and behaves; one they removed goes from the task's too),
// over what agy wrote there; the task dir among the trusted workspaces,
// and each ro repo by both its link in the task dir (agyROPaths, what agy
// gets) and its own path (where the link resolves); the Gemini provider
// while $GEMINI_API_KEY is passed (only if the settings name no provider
// of their own; taken out again once the key is
// gone, if atl set it: agyProviderMark); the first-run screens marked
// done (unless agy recorded them itself: seedAgyOnboarding); copies of the user's rules
// and instructions (seedAgyUser) and of the project files
// of the login `atl token` stored (seedAgyProject). The dir is the task's
// to write (its container mounts it), so it is reached through package
// nofollow: a symlink in it is never read or written through. With the
// sandbox off agy uses the user's own ~/.gemini, which atl leaves alone:
// agy asks there whether to trust the task dir (as Claude Code does on the
// host), so that hooks a task wrote into its .agents/hooks.json while it
// was sandboxed never run on the host unasked.
func (a *App) seedAgyDir(t *model.Task) error {
	taskDir := a.Paths.TaskDir(t.Slug)
	if a.Sandbox == nil {
		return nil
	}
	who := "task " + t.Slug
	dir := a.Paths.AgyDir(t.Slug)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	d, err := nofollow.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	if err := d.MkdirAll(filepath.Dir(agyOnboardRel), 0o700); err != nil {
		return fmt.Errorf("%s: Antigravity config dir: %w", who, err)
	}
	settings := map[string]any{}
	if data, err := d.ReadFile(agySettingsRel, maxAgySettings); err == nil {
		if s, err := gen.ParseJSONObject(data); err == nil {
			settings = s
		}
	}
	user := userAgyDir()
	userSettings, err := a.userAgySettings(user)
	if err != nil {
		// The task keeps the copy it has.
		a.warnf("%s: copy the settings of your Antigravity config: %v", who, err)
	} else if err := mergeUserAgySettings(d, settings, userSettings); err != nil {
		return fmt.Errorf("%s: Antigravity config dir: %w", who, err)
	}
	// The container sees the task dir and the ro repos at the same paths
	// (sandboxSpecFor).
	for _, dir := range append(append([]string{taskDir}, a.agyROPaths(t)...), a.roPaths(t)...) {
		addTrusted(settings, dir)
	}
	_, markErr := d.Lstat(agyProviderMark)
	marked := markErr == nil
	_, has := settings["modelProvider"]
	mark := marked
	switch key := os.Getenv("GEMINI_API_KEY") != ""; {
	case key && !has:
		settings["modelProvider"] = "gemini"
		mark = true
	case key:
		// The user's (or agy's) own choice, or the one atl set: kept.
	case marked:
		if settings["modelProvider"] == "gemini" {
			delete(settings, "modelProvider")
		}
		mark = false
	}
	data, err := gen.EncodeJSON(settings)
	if err != nil {
		return err
	}
	if err := d.WriteFile(agySettingsRel, data, 0o600); err != nil {
		return fmt.Errorf("%s: Antigravity settings: %w", who, err)
	}
	switch {
	case mark && !marked:
		err = d.WriteFile(agyProviderMark, []byte("modelProvider gemini, set by atl for $GEMINI_API_KEY\n"), 0o600)
	case !mark && marked:
		if err = d.Remove(agyProviderMark); errors.Is(err, os.ErrNotExist) {
			err = nil
		}
	}
	if err != nil {
		return fmt.Errorf("%s: Antigravity config dir: %w", who, err)
	}
	if seedAgyOnboarding(d) {
		if err := d.WriteFile(agyOnboardRel, []byte(agyOnboarding), 0o600); err != nil {
			return fmt.Errorf("%s: Antigravity onboarding: %w", who, err)
		}
	}
	a.seedAgyUser(d, user, who)
	if err := a.seedAgyProject(d); err != nil {
		a.warnf("%s: copy the project files of Antigravity's login: %v", who, err)
	}
	return nil
}

// seedAgyOnboarding reports whether seedAgyDir writes agyOnboarding in the
// task's agy config dir d: when there is no record of agy's first-run
// screens there, or the one atl seeded before (agyOnboardingOld). What
// agy recorded itself is left alone, and so is anything but a regular
// file (never read through).
func seedAgyOnboarding(d *nofollow.Dir) bool {
	fi, err := d.Lstat(agyOnboardRel)
	if errors.Is(err, os.ErrNotExist) {
		return true
	}
	if err != nil || !fi.Mode().IsRegular() {
		return false
	}
	data, err := d.ReadFile(agyOnboardRel, int64(len(agyOnboardingOld)))
	return err == nil && string(data) == agyOnboardingOld
}

// paths) if it is missing. The settings are a task's own: a
// trustedWorkspaces that is not a list is replaced.
func addTrusted(settings map[string]any, dir string) {
	list, _ := settings["trustedWorkspaces"].([]any)
	if !slices.ContainsFunc(list, func(e any) bool { s, ok := e.(string); return ok && s == dir }) {
		list = append(list, dir)
	}
	settings["trustedWorkspaces"] = list
}

// agyResumable returns nil if `agy --resume <id>` with the config dir cfg
// can find the past session s's conversation: agy keeps each one in
// conversations/<conversation id>.db, a regular file (brain/<id> alone is
// not enough: pruneAgyDir keeps a closed task's transcripts there, not
// its conversations). A task's own config dir is the task's to write (its
// container mounts it): the path is walked without following a symlink in
// it (package nofollow), only cfg itself is resolved (atl chose it, or it
// is the user's ~/.gemini).
func agyResumable(cfg string, s model.Session) error {
	id := s.ClaudeSessionID
	if id == "" || id == "." || id == ".." || strings.ContainsAny(id, `/\`) {
		return fmt.Errorf("its conversation id %q is not one agy keeps a conversation under", id)
	}
	if cfg == "" {
		return errors.New("there is no Antigravity config dir (no home directory)")
	}
	missing := fmt.Errorf("Antigravity has no conversation %q in %s, so agy --resume cannot find it", id, filepath.Join(cfg, agyConversationsRel))
	root := cfg
	if r, err := filepath.EvalSymlinks(cfg); err == nil {
		root = r
	}
	d, err := nofollow.Open(root)
	if err != nil {
		return missing
	}
	defer d.Close()
	if fi, err := d.Lstat(agyConversationsRel + "/" + id + ".db"); err != nil || !fi.Mode().IsRegular() {
		return missing
	}
	return nil
}
