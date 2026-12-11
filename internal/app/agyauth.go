package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"unicode"
	"unicode/utf8"

	"github.com/andreujuanc/atelier/internal/gen"
	"github.com/andreujuanc/atelier/internal/harness"
	"github.com/andreujuanc/atelier/internal/learn"
	"github.com/andreujuanc/atelier/internal/model"
	"github.com/andreujuanc/atelier/internal/nofollow"
	"github.com/andreujuanc/atelier/internal/sandbox"
)

// Antigravity's login for sandboxed sessions. `atl token --agent
// antigravity` runs agy in a throwaway container of the task image with a
// scratch home (AgyLogin); once the user logged in and quit it, atl keeps
// three files of what agy saved there in Paths.AgyAuthDir, which no task
// container mounts: the OAuth token and agy's default project
// (agyAuthFiles). A login with a Google Cloud project (the choice for a
// work account) saves the same files: its token also names the project
// and region, which agy reads from it. Each task container then gets the token file read-only
// at its own place in the task's agy config dir (sandboxSpecFor), and
// copies of the project files (seedAgyDir). agy refreshes an expired
// access token in memory and only warns that it cannot save it. Nothing
// of the task's copy is ever read back. With the sandbox off agy uses the
// user's own ~/.gemini and login. See docs/harness.md#authentication.

// Where agy keeps its login and the default project it goes with,
// relative to its config dir (~/.gemini). Without the project files agy
// answers "Model unavailable".
const (
	agyTokenRel     = "antigravity-cli/antigravity-oauth-token"
	agyProjectIDRel = "antigravity-cli/cache/default_project_id.txt"
	agyProjectRel   = "config/projects/default-cli-project.json"
	maxAgyAuthFile  = 64 << 10
)

// agyAuthFile is a file of agy's login that atl keeps: rel in agy's
// config dir, under its base name in Paths.AgyAuthDir; check validates
// it without ever putting its content in an error.
type agyAuthFile struct {
	rel   string
	check func([]byte) error
}

// agyAuthFiles are the files of agy's login, the token first (without it
// there is no login); it is written last, so that its presence means the
// whole login is there.
var agyAuthFiles = []agyAuthFile{
	{agyTokenRel, checkAgyToken},
	{agyProjectIDRel, checkAgyProjectID},
	{agyProjectRel, checkAgyProject},
}

// checkAgyToken accepts agy's OAuth token file: a JSON object whose token
// has a refresh token (agy refreshes the access token with it).
func checkAgyToken(data []byte) error {
	var root, tok map[string]json.RawMessage
	if json.Unmarshal(data, &root) != nil || root == nil {
		return errors.New("is not a JSON object")
	}
	if json.Unmarshal(root["token"], &tok) != nil || tok == nil {
		return errors.New("has no token object")
	}
	var refresh string
	if json.Unmarshal(tok["refresh_token"], &refresh) != nil || refresh == "" {
		return errors.New("has no refresh token (token.refresh_token)")
	}
	return nil
}

// checkAgyProjectID accepts agy's default project ID: one line of text.
func checkAgyProjectID(data []byte) error {
	s := strings.TrimSpace(string(data))
	if s == "" {
		return errors.New("is empty")
	}
	if !utf8.ValidString(s) || strings.ContainsFunc(s, unicode.IsControl) {
		return errors.New("is not one line of text")
	}
	return nil
}

// checkAgyProject accepts agy's default project: a JSON object.
func checkAgyProject(data []byte) error {
	if _, err := gen.ParseJSONObject(data); err != nil {
		return errors.New("is not a JSON object")
	}
	return nil
}

// errNoAgyLogin is AgyLogin's error when agy saved no login.
var errNoAgyLogin = errors.New("agy saved no login: in agy choose Sign in with Google (personal account) or Use a Google Cloud project " +
	"(work account), and /quit it only once its prompt shows; nothing stored")

// agyScratchPrefix starts the name of AgyLogin's scratch home, in the run
// root (which no container mounts but the login's own).
const agyScratchPrefix = "agy-login-"

// agyLoginWindow is the window of TokenSession that AgyLogin runs agy in.
const agyLoginWindow = "agy-login"

// agyLoginScript runs in the login window: it says what to do, waits for
// Enter (the user's client is attached by then, so docker run reads the
// window's real size), runs agy in its container ("$@", see agyLoginArgv),
// with the helper of tokenContainerScript that sends the window's size
// again, then waits for Enter so that agy's last screen can be read. The
// tmux server's environment may hold credentials (atl's own, or ones an
// older atl put there for sessions): they are not for this window (docker
// run passes only the variables it names).
const agyLoginScript = `unset CLAUDE_CODE_OAUTH_TOKEN ANTHROPIC_API_KEY GEMINI_API_KEY AGY_ADC_AUTH
cat << 'EOF'
Antigravity login for atl's task sessions

atl runs agy in a throwaway container. In agy:
  1. choose "Sign in with Google" for a personal account (Google AI plans),
     or "Use a Google Cloud project" for a work (Google Workspace) account;
  2. open the URL it shows in your browser and approve;
  3. paste the code the browser shows back into agy;
  4. Google Cloud only: choose a Gemini Enterprise licence or pay-as-you-go
     (Vertex AI, billed to the project), then enter the project ID and the
     location;
  5. once agy's prompt shows, type /quit and press Enter.

atl then keeps the login (agy's OAuth token, with the Google Cloud project
and location if you chose one, and its default project) in the workspace's
run dir. Task containers get the token read-only: every task's agent can
read it and act as your Google account within its scope.

EOF
printf '%s ' 'Press Enter to start agy.'
read -r _
(for d in 1 2 4; do sleep $d; kill -WINCH 0 || exit 0; done) < /dev/null > /dev/null 2>&1 &
"$@"
kill $! 2> /dev/null
printf '\n%s ' 'Press Enter to go back to atl (it keeps the login agy saved).'
read -r _`

// agyLoginArgv is the command of the login window: agyLoginScript running
// agy in a throwaway container named name of the task image image (`docker run
// --rm -it --pull=never`, as the user running atl), with the scratch home
// home mounted at its own path as $HOME and no other mount, and no
// variable but TERM, LANG, HOME and agy's settings for a container
// (its Harness.ContainerEnv: its login in a file, no self-update).
func (a *App) agyLoginArgv(image, name, home string) []string {
	argv := []string{"sh", "-c", agyLoginScript, "atl-agy-login",
		"docker", "run", "--rm", "-it", "--pull=never", "--name", name, "--user", sandboxUser(),
		"-e", "TERM", "-e", "LANG", "-e", "HOME=" + home}
	env := harness.MustGet(harness.Antigravity).ContainerEnv()
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		argv = append(argv, "-e", k+"="+env[k])
	}
	return append(argv, "--mount", "type=bind,src="+home+",dst="+home, "--workdir", filepath.Join(home, "work"),
		image, "agy")
}

// AgyLogin logs Antigravity in for sandboxed sessions: it runs agy
// (agyLoginArgv) in a tmux window the user is attached to (attach runs
// the attach command with the terminal), with a scratch home in the run
// root, then keeps the login agy saved there (storeAgyLogin). The scratch
// home is removed whatever happens (and those an earlier run left first).
// Nothing of the login is printed or put on a command line.
func (a *App) AgyLogin(ctx context.Context, attach func(*exec.Cmd) error) error {
	if err := outsideSandbox("log in to Antigravity"); err != nil {
		return err
	}
	if a.Sandbox == nil {
		return errors.New("with the sandbox off, Antigravity sessions run your own agy with your own ~/.gemini: log in there (run agy)")
	}
	image, err := a.checkTokenImage(ctx, harness.MustGet(harness.Antigravity), "its agy makes the login")
	if err != nil {
		return err
	}
	root := a.Paths.RunRoot()
	// Held until the scratch home is gone (recoverTokenLogin removes
	// those of an atl that died, never one of a login that runs).
	lock, err := a.lockTokenLogin(ctx)
	if err != nil {
		return err
	}
	defer lock.release()
	a.removeAgyScratch(ctx)
	home, err := os.MkdirTemp(root, agyScratchPrefix) // mode 0700
	if err != nil {
		return err
	}
	defer func() {
		if err := os.RemoveAll(home); err != nil {
			a.warnf(ctx, "remove %s (it may hold agy's login): %v", home, err)
		}
	}()
	work := filepath.Join(home, "work")
	if err := os.Mkdir(work, 0o700); err != nil {
		return err
	}
	// agy need not ask whether to trust the dir it starts in.
	settings, err := gen.EncodeJSON(map[string]any{"trustedWorkspaces": []any{work}})
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(home, ".gemini", "antigravity-cli"), 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(home, ".gemini", filepath.FromSlash(agySettingsRel)), settings, 0o600); err != nil {
		return err
	}
	if _, _, err := a.runTokenWindow(ctx, lock, attach, agyLoginWindow, func(name string) []string { return a.agyLoginArgv(image, name, home) }); err != nil {
		return err
	}
	return a.storeAgyLogin(home)
}

// removeAgyScratch removes the scratch homes of earlier logins (an atl
// that died before it could): they may hold a login.
func (a *App) removeAgyScratch(ctx context.Context) {
	old, _ := filepath.Glob(filepath.Join(a.Paths.RunRoot(), agyScratchPrefix+"*"))
	for _, p := range old {
		if err := os.RemoveAll(p); err != nil {
			a.warnf(ctx, "remove %s (it may hold agy's login): %v", p, err)
		}
	}
}

// storeAgyLogin copies agyAuthFiles from the ~/.gemini of the scratch home
// home, which the login's container could write, into Paths.AgyAuthDir
// (mode 0700, files 0600, replaced atomically): each read through package
// nofollow (a symlink is never followed, only regular files are read, at
// most maxAgyAuthFile bytes) and checked first. Nothing is stored unless
// all are there and pass. No error holds any of their content.
func (a *App) storeAgyLogin(home string) error {
	src, err := nofollow.Open(filepath.Join(home, ".gemini"))
	if errors.Is(err, fs.ErrNotExist) {
		return errNoAgyLogin
	}
	if err != nil {
		return fmt.Errorf("agy's config dir in the login container: %w; nothing stored", err)
	}
	defer src.Close()
	data := make([][]byte, len(agyAuthFiles))
	for i, f := range agyAuthFiles {
		b, err := src.ReadFile(f.rel, maxAgyAuthFile)
		switch {
		case errors.Is(err, fs.ErrNotExist) && f.rel == agyTokenRel:
			return errNoAgyLogin
		case errors.Is(err, fs.ErrNotExist):
			return fmt.Errorf("agy saved a login but not ~/.gemini/%s, which it needs too; nothing stored: run atl harness login antigravity again", f.rel)
		case err != nil:
			return fmt.Errorf("agy's ~/.gemini/%s: %w; nothing stored", f.rel, err)
		}
		if err := f.check(b); err != nil {
			return fmt.Errorf("agy's ~/.gemini/%s %v; nothing stored", f.rel, err)
		}
		data[i] = b
	}
	dir := a.Paths.AgyAuthDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return err
	}
	d, err := nofollow.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	for i := len(agyAuthFiles) - 1; i >= 0; i-- {
		if err := d.WriteFile(path.Base(agyAuthFiles[i].rel), data[i], 0o600); err != nil {
			return fmt.Errorf("store agy's login: %w", err)
		}
	}
	return nil
}

// agyAuthToken returns the token file `atl harness login antigravity`
// stored (Paths.AgyAuthToken), "" when there is none (or it is not a
// regular file).
func (a *App) agyAuthToken() string {
	p := a.Paths.AgyAuthToken()
	if fi, err := os.Lstat(p); err == nil && fi.Mode().IsRegular() {
		return p
	}
	return ""
}

// agyLoginLabel is the label of a task container that names the login
// whose token it mounts (agyLoginID).
const agyLoginLabel = "atelier.agy-login"

// agyLoginID names the login of the token file tok (agyAuthToken): a
// short hash of its content, read through package nofollow (at most
// maxAgyAuthFile bytes). The token is a random secret, so the hash tells
// nothing of it; it is a label, not in the environment, for the task's
// agent not to see it anyway.
func agyLoginID(tok string) (string, error) {
	d, err := nofollow.Open(filepath.Dir(tok))
	if err != nil {
		return "", err
	}
	defer d.Close()
	data, err := d.ReadFile(filepath.Base(tok), maxAgyAuthFile)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])[:16], nil
}

// prepareAgyTokenMount makes the place of agy's token in a task's agy
// config dir dir (which the task can write) a regular file, for the
// stored token to be mounted on read-only: whatever else is there (a
// directory, a symlink, a FIFO, and antigravity-cli itself if it is not a
// directory) is removed, without following a symlink, and an empty file
// made. A regular file is left (with the token mounted on it in a running
// container, it cannot be replaced anyway): what the task wrote there is
// hidden by the mount and never read.
func prepareAgyTokenMount(dir string) error {
	d, err := nofollow.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	parent := path.Dir(agyTokenRel)
	if fi, err := d.Lstat(parent); err == nil && !fi.IsDir() {
		if err := d.RemoveAll(parent); err != nil {
			return err
		}
	}
	if err := d.MkdirAll(parent, 0o700); err != nil {
		return err
	}
	fi, err := d.Lstat(agyTokenRel)
	switch {
	case err == nil && fi.Mode().IsRegular():
		return nil
	case err == nil:
		if err := d.RemoveAll(agyTokenRel); err != nil {
			return err
		}
	case !errors.Is(err, fs.ErrNotExist):
		return err
	}
	return d.CreateExcl(agyTokenRel, nil, 0o600)
}

// seedAgyProject copies the project files of agy's login (agyAuthFiles
// but the token) from Paths.AgyAuthDir into the task's agy config dir d,
// where agy expects them; none are there without a login.
func (a *App) seedAgyProject(d *nofollow.Dir) error {
	auth, err := nofollow.Open(a.Paths.AgyAuthDir())
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer auth.Close()
	var errs []error
	for _, f := range agyAuthFiles {
		if f.rel == agyTokenRel {
			continue
		}
		data, err := auth.ReadFile(path.Base(f.rel), maxAgyAuthFile)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err == nil {
			err = writeSeeded(d, f.rel, data)
		}
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// writeSeeded writes data to rel in d, a config dir the task can write:
// the directories on the way made, a directory in rel's place removed
// first (a symlink or file there is replaced by WriteFile).
func writeSeeded(d *nofollow.Dir, rel string, data []byte) error {
	if dir := path.Dir(rel); dir != "." {
		if err := d.MkdirAll(dir, 0o700); err != nil {
			return err
		}
	}
	if fi, err := d.Lstat(rel); err == nil && fi.IsDir() {
		if err := d.RemoveAll(rel); err != nil {
			return err
		}
	}
	return d.WriteFile(rel, data, 0o600)
}

// What a task's agy config dir gets copied from the user's ~/.gemini at
// each launch (seedAgyUser), besides their settings (userAgySettings, an
// allow-list of keys): their global rules (agyRulesRel, *.md) and
// instructions (AGENTS.md, GEMINI.md), plain text. Nothing else: not
// their MCP servers (config/mcp_config.json: an env or header there may
// hold a secret; a task's go in its repo's .agents/mcp_config.json, or
// are added inside the task), login, hooks, skills, plugins (which may
// bundle MCP servers and hooks of their own), conversations or caches.
const (
	agyRulesRel   = "config/rules"
	maxAgyUserNum = 256
	maxAgyUser    = 1 << 20
	// agyUserKeysMark, in a task's agy config dir, lists the settings
	// keys last copied from the user's (JSON), so that one the user
	// removed goes from the task's too.
	agyUserKeysMark = ".atl-user-settings"
)

var agyUserFiles = []string{"AGENTS.md", "GEMINI.md"}

// agyUserSettingKeys are the keys of the user's agy settings a task gets
// (agy's settings reference, docs/cli/reference): how agy looks and
// behaves for the user, with a plain value (a string, a number or a
// bool), none of which holds a secret. Never copied: what decides what
// the agent may do unasked (agentMode, toolPermission, permissions,
// allowNonWorkspaceAccess, enableTerminalSandbox: a task starts from
// agy's defaults, and keeps what is set inside it), what atl sets itself
// (trustedWorkspaces, modelProvider), host commands and paths (editor,
// statusLine, title), and objects that can hold credentials or
// endpoints (sandboxProxy, customModelsConfig, gcp).
var agyUserSettingKeys = map[string]bool{
	"colorScheme": true, "altScreenMode": true, "artifactReviewPolicy": true, "notifications": true,
	"showTips": true, "showFeedbackSurvey": true, "editorMode": true, "vimInsertFirst": true,
	"useG1Credits": true, "verbosity": true, "runningLightSpeed": true, "copyOnSelect": true,
	"hideActiveItems": true, "pickerGrouping": true, "queuedMessages": true,
	"clearScrollbackOnResize": true, "disableSlashCommands": true, "historySize": true, "model": true,
	"useTerminalCursor": true,
}

// forbiddenAgySource reports whether real (a resolved path) is, or is in,
// what is never copied from the user's agy config dir user, even through
// a symlink: agy's login, conversations and caches, atl's stored login,
// and the Google credentials dirs.
func (a *App) forbiddenAgySource(user, real string) bool {
	root := user
	if r, err := filepath.EvalSymlinks(user); err == nil {
		root = r
	}
	cli := filepath.Join(root, "antigravity-cli")
	forbidden := []string{filepath.Join(cli, "antigravity-oauth-token"), filepath.Join(cli, "brain"), filepath.Join(cli, "conversations"),
		filepath.Join(cli, "cache"), a.Paths.AgyAuthDir()}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		for _, g := range sandbox.GoogleLoginDirs(home) {
			// The user's agy config dir itself is what is copied from
			// (its forbidden parts are above).
			if g.Path != user && g.Path != root {
				forbidden = append(forbidden, g.Path)
			}
		}
	}
	for _, f := range forbidden {
		if r, err := filepath.EvalSymlinks(f); err == nil {
			f = r
		}
		if rel, err := filepath.Rel(f, real); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

// readUserAgyFile reads src, a file of the user's agy config dir user
// (symlinks followed: it is the user's), at most max bytes: an error
// satisfying fs.ErrNotExist when it is not there, another when it is not
// a regular file, too large, or forbidden (forbiddenAgySource).
func (a *App) readUserAgyFile(user, src string, max int64) ([]byte, error) {
	real, err := filepath.EvalSymlinks(src)
	if err != nil {
		return nil, err
	}
	if a.forbiddenAgySource(user, real) {
		return nil, fmt.Errorf("%s leads to agy's login, conversations or cache: not copied", src)
	}
	f, err := os.OpenFile(real, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil {
		return nil, err
	} else if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", src)
	}
	data, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > max {
		return nil, fmt.Errorf("%s is over %d KiB", src, max>>10)
	}
	return data, nil
}

// userAgySettings returns the user's agy settings (antigravity-cli/
// settings.json in their config dir user), for a task: only the keys in
// agyUserSettingKeys, each with a plain value (a string, a number or a
// bool; another is left out). nil when there are none.
func (a *App) userAgySettings(user string) (map[string]any, error) {
	if user == "" {
		return nil, nil
	}
	data, err := a.readUserAgyFile(user, filepath.Join(user, filepath.FromSlash(agySettingsRel)), maxAgySettings)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	s, err := gen.ParseJSONObject(data)
	if err != nil {
		return nil, fmt.Errorf("%s: not a JSON object", filepath.Join(user, filepath.FromSlash(agySettingsRel)))
	}
	for k, v := range s {
		switch v.(type) {
		case string, bool, float64, json.Number:
			if agyUserSettingKeys[k] {
				continue
			}
		}
		delete(s, k)
	}
	return s, nil
}

// mergeUserAgySettings sets the user's settings user over settings, a
// task's (what agy wrote there is kept), and takes out those the user had
// at the last launch and no longer has (agyUserKeysMark, in d), whose
// list it then updates.
func mergeUserAgySettings(d *nofollow.Dir, settings, user map[string]any) error {
	if data, err := d.ReadFile(agyUserKeysMark, maxAgyAuthFile); err == nil {
		var prev []string
		if json.Unmarshal(data, &prev) == nil {
			for _, k := range prev {
				if _, still := user[k]; !still {
					delete(settings, k)
				}
			}
		}
	}
	keys := make([]string, 0, len(user))
	for k, v := range user {
		settings[k] = v
		keys = append(keys, k)
	}
	if len(keys) == 0 {
		if err := d.Remove(agyUserKeysMark); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	}
	slices.Sort(keys)
	data, err := json.Marshal(keys)
	if err != nil {
		return err
	}
	return d.WriteFile(agyUserKeysMark, append(data, '\n'), 0o600)
}

// seedAgyUser refreshes, in the task's agy config dir d, the copies of the
// user's agyUserFiles and rules from their config dir user ("": none):
// each replaced, or removed when the user has none. A failure is a
// warning (who names the task).
func (a *App) seedAgyUser(ctx context.Context, d *nofollow.Dir, user, who string) {
	warn := func(what string, err error) {
		a.warnf(ctx, "%s: copy %s of your Antigravity config: %v", who, what, err)
	}
	for _, rel := range agyUserFiles {
		var data []byte
		err := fs.ErrNotExist
		if user != "" {
			data, err = a.readUserAgyFile(user, filepath.Join(user, filepath.FromSlash(rel)), maxAgyUser)
		}
		if errors.Is(err, fs.ErrNotExist) {
			if err := d.RemoveAll(rel); err != nil {
				warn(rel, err)
			}
			continue
		}
		if err == nil {
			err = writeSeeded(d, rel, data)
		} else if rerr := d.RemoveAll(rel); rerr != nil {
			err = errors.Join(err, rerr)
		}
		if err != nil {
			warn(rel, err)
		}
	}
	if err := d.RemoveAll(agyRulesRel); err != nil {
		warn(agyRulesRel, err)
		return
	}
	if user == "" {
		return
	}
	rules := filepath.Join(user, filepath.FromSlash(agyRulesRel))
	entries, err := os.ReadDir(rules)
	if errors.Is(err, fs.ErrNotExist) {
		return
	}
	if err != nil {
		warn(agyRulesRel, err)
		return
	}
	n := 0
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".md") || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		if n++; n > maxAgyUserNum {
			warn(agyRulesRel, fmt.Errorf("more than %d rules; the rest are not copied", maxAgyUserNum))
			break
		}
		data, err := a.readUserAgyFile(user, filepath.Join(rules, e.Name()), maxAgyUser)
		if err == nil {
			err = writeSeeded(d, agyRulesRel+"/"+e.Name(), data)
		}
		if err != nil {
			warn(agyRulesRel+"/"+e.Name(), err)
		}
	}
}

// maxAgyKept is the largest file pruneAgyDir keeps: a larger one (which
// atl learn would not read whole anyway) goes.
const maxAgyKept = 64 << 20

// agyKept are what pruneAgyDir keeps of a closed task's agy config dir,
// split paths of plain files: agy's input history and the transcript of
// each conversation in ids (those of the task's sessions; an id that is
// not learn.AgyIDOK is left out). atl learn reads them (docs/harness.md).
func agyKept(ids map[string]bool) [][]string {
	kept := [][]string{{"antigravity-cli", "history.jsonl"}}
	for id := range ids {
		if learn.AgyIDOK(id) {
			kept = append(kept, strings.Split(learn.AgyTranscriptRel(id), "/"))
		}
	}
	return kept
}

// agyConversationIDs returns the agy conversation ids of t's Antigravity
// sessions: each one's current id and those session_transcripts holds for
// it (agy moves a session to a new id on /clear).
func (a *App) agyConversationIDs(ctx context.Context, t *model.Task) (map[string]bool, error) {
	sessions, err := a.Store.ListSessions(ctx, t.ID)
	if err != nil {
		return nil, err
	}
	var sids []int64
	ids := map[string]bool{}
	for _, s := range sessions {
		if s.Harness == string(harness.Antigravity) {
			sids = append(sids, s.ID)
			if s.ClaudeSessionID != "" {
				ids[s.ClaudeSessionID] = true
			}
		}
	}
	if len(sids) == 0 {
		return ids, nil
	}
	paths, err := a.Store.ListSessionTranscripts(ctx, sids)
	if err != nil {
		return nil, err
	}
	for _, ps := range paths {
		for _, id := range ps {
			ids[id] = true
		}
	}
	return ids, nil
}

// pruneAgyDir empties the task's agy config dir when the task closes but
// for its conversation logs (agyKept: the transcripts of ids, the task's
// conversations, and the input history), which atl learn still reads for
// closed tasks, as pruneClaudeDir keeps Claude Code's transcripts. All
// else goes (settings, caches, the login's copies, the token's mount
// point, conversations atl does not know of), and so does anything in a
// kept place that is not a plain file (a symlink, a FIFO) or is over
// maxAgyKept, and every directory left empty. The task's container is
// gone; still, the dir is walked through package nofollow. Failures are
// warnings.
func (a *App) pruneAgyDir(ctx context.Context, t *model.Task, ids map[string]bool) {
	dir := a.Paths.AgyDir(t.Slug)
	d, err := nofollow.Open(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return
	}
	if err != nil {
		a.warnf(ctx, "task %s: %v", t.Slug, err)
		return
	}
	pruneKept(d, ".", agyKept(ids), maxAgyKept, func(err error) { a.warnf(ctx, "task %s: %v", t.Slug, err) })
	d.Close()
	os.Remove(dir) // only if empty
}

// pruneKept removes from the directory rel of d everything but the plain
// files at pats (paths below rel, split) of at most max bytes, and the
// directories on their way unless left empty.
func pruneKept(d *nofollow.Dir, rel string, pats [][]string, max int64, warn func(error)) {
	names, err := d.ReadDirNames(rel)
	if err != nil {
		warn(err)
		return
	}
	for _, name := range names {
		p := name
		if rel != "." {
			p = rel + "/" + name
		}
		leaf := false
		var sub [][]string
		for _, pat := range pats {
			if pat[0] != name {
				continue
			}
			if len(pat) == 1 {
				leaf = true
			} else {
				sub = append(sub, pat[1:])
			}
		}
		fi, err := d.Lstat(p)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			warn(err)
			continue
		}
		switch {
		case leaf && fi.Mode().IsRegular() && fi.Size() <= max:
			continue
		case len(sub) > 0 && fi.IsDir():
			pruneKept(d, p, sub, max, warn)
			if left, err := d.ReadDirNames(p); err == nil && len(left) == 0 {
				if err := d.Remove(p); err != nil {
					warn(err)
				}
			}
			continue
		}
		if err := d.RemoveAll(p); err != nil {
			warn(err)
		}
	}
}
