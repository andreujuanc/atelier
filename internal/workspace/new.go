package workspace

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/BurntSushi/toml"

	"github.com/andreujuanc/atelier/internal/harness"
	"github.com/andreujuanc/atelier/internal/sandbox"
)

// settingKeys are atelier.toml's keys, in the order of the design's table.
var settingKeys = []string{"repos", "git_config", "context", "tmux_socket", "harness", "sandbox.image", "sandbox.mounts", "sandbox.context", "sandbox.registries"}

// getKey returns setting key of c; sandbox.mounts joined with ':' (a
// mount never contains one).
func getKey(c *Config, key string) string {
	sb := c.Sandbox
	if sb == nil {
		sb = &SandboxConfig{}
	}
	switch key {
	case "repos":
		return c.Repos
	case "git_config":
		return c.GitConfig
	case "context":
		return c.Context
	case "tmux_socket":
		return c.TmuxSocket
	case "sandbox.image":
		return sb.Image
	case "sandbox.mounts":
		return strings.Join(sb.Mounts, ":")
	case "sandbox.context":
		return sb.Context
	case "sandbox.registries":
		return strings.Join(sb.Registries, ",")
	case "harness":
		return c.Harness
	}
	return ""
}

// setKey sets setting key of c to v; sandbox.mounts from a ':'-separated
// list (empty parts dropped), sandbox.registries from a list separated by
// commas or blanks.
func setKey(c *Config, key, v string) {
	if c.Sandbox == nil {
		c.Sandbox = &SandboxConfig{}
	}
	switch key {
	case "repos":
		c.Repos = v
	case "git_config":
		c.GitConfig = v
	case "context":
		c.Context = v
	case "tmux_socket":
		c.TmuxSocket = v
	case "sandbox.image":
		c.Sandbox.Image = v
	case "sandbox.mounts":
		c.Sandbox.Mounts = nil
		for _, m := range strings.Split(v, ":") {
			if m = strings.TrimSpace(m); m != "" {
				c.Sandbox.Mounts = append(c.Sandbox.Mounts, m)
			}
		}
	case "sandbox.context":
		c.Sandbox.Context = v
	case "sandbox.registries":
		c.Sandbox.Registries = strings.FieldsFunc(v, func(r rune) bool { return r == ',' || unicode.IsSpace(r) })
	case "harness":
		c.Harness = v
	}
}

// fill sets each setting dst does not have to src's, recording in from
// where it came (source(key)) when from is not nil.
func fill(dst *Config, src Config, from map[string]string, source func(key string) string) {
	for _, k := range settingKeys {
		if getKey(dst, k) != "" {
			continue
		}
		if v := getKey(&src, k); v != "" {
			setKey(dst, k, v)
			if from != nil {
				from[k] = source(k)
			}
		}
	}
}

// envFillKeys are the settings `atl workspace new` takes from the user's
// environment.
var envFillKeys = []string{"repos", "context", "sandbox.image", "sandbox.mounts", "sandbox.context", "sandbox.registries"}

// keyVar is the environment variable of a setting.
func keyVar(key string) string {
	for v, k := range envKeys {
		if k == key {
			return v
		}
	}
	return ""
}

// envConfig is the settings the user's environment gives `atl workspace
// new` ($ATL_REPOS, $ATL_SANDBOX_MOUNTS, $ATL_SANDBOX_IMAGE,
// $ATL_SANDBOX_CONTEXT, $ATL_CONTEXT); values atl set itself for a
// workspace (see AtlSet) are not taken: they are that workspace's.
func envConfig() Config {
	var c Config
	for _, k := range envFillKeys {
		setKey(&c, k, UserEnv(keyVar(k)))
	}
	return c
}

// FillFromEnv sets the settings c does not have from the user's
// environment (see envConfig), so that `atl workspace new` run in an old
// box writes that box's settings.
func FillFromEnv(c *Config) { fill(c, envConfig(), nil, nil) }

// Plan is what Create writes for a new or adopted workspace, as Prepare
// computed it (without writing anything).
type Plan struct {
	Name, Dir string
	// Adopt is true when the directory exists (without atelier.toml): it
	// is adopted, its contents kept.
	Adopt bool
	// Config is the content of atelier.toml.
	Config Config
	// Settings are the settings written, in atelier.toml's order, each
	// with where it came from.
	Settings []PlannedSetting
	// Skipped are the values of the box's devcontainer.json not taken,
	// each with the reason.
	Skipped  []string
	Warnings []string
	Notes    []string // on what Prepare decided

	// ReposDir is the repos directory, absolute (ValidateReposDir checked
	// it); ReposFound are the git repos found in it.
	ReposDir   string
	ReposFound []string
	// Agents are the agent CLIs chosen for the workspace: Write enables
	// them, a [harnesses.<name>] table each (with those of
	// Config.Harnesses).
	Agents []harness.Name

	keepTmux bool
}

// PlannedSetting is one setting a Plan writes.
type PlannedSetting struct {
	Key   string
	Value string // as shown: a path with "~" for the home directory, a context quoted and shortened
	From  string // "--repos", ".devcontainer/devcontainer.json", "$ATL_REPOS", ...
}

func (s PlannedSetting) String() string { return s.Key + " = " + s.Value + " (from " + s.From + ")" }

// flagSource names the `atl workspace new` flag of a setting.
func flagSource(key string) string {
	switch key {
	case "repos":
		return "--repos"
	case "sandbox.mounts":
		return "--mount"
	case "sandbox.image":
		return "--image"
	case "harness":
		return "--harness"
	}
	return "the command line"
}

// Create makes workspace name under root as Prepare plans it, with flags
// the settings given on the command line, and returns the plan.
func Create(root, name string, flags Config) (*Plan, error) {
	p, err := Prepare(root, name, flags)
	if err != nil {
		return nil, err
	}
	return p, p.Write()
}

// Prepare computes, without writing anything, what Create writes for
// workspace name under root: its atelier.toml and its directories. A
// directory that exists without atelier.toml is adopted (its contents are
// kept); one with atelier.toml is refused.
//
// Each setting comes from, in order: flags (the command line); when
// adopting, the box's .devcontainer/devcontainer.json in the directory
// (see readDevcontainer); the user's environment (see envConfig); else
// the default (not written). The repos dir has none: without one it
// refuses with a *ReposError, as it does when ValidateReposDir refuses
// the one given. Relative and "~" paths in repos and sandbox.mounts are
// made absolute (relative to the current directory; a mount starting with
// "~/" is kept as written); a repos directory inside the workspace is
// written relative to it.
//
// A directory that has a database (data/atelier.db) was a devcontainer
// box's workspace. Adopted inside that box (the user's $ATL_WORKSPACE is
// that directory) while $ATL_TMUX_SOCKET is not the user's, it writes
// tmux_socket = "default": the box's atl ran its sessions on tmux's
// default server, and on atl-<name> it would not see them, so it would
// take them for stopped and end them. Anywhere else (on the host) it needs
// the repos, the box's canonical clones, and refuses without them (an
// *AdoptDBError): the defaults would leave the box's repos and mounts
// behind.
func Prepare(root, name string, flags Config) (*Plan, error) {
	if err := CheckName(name); err != nil {
		return nil, err
	}
	dir := filepath.Join(root, name)
	if err := CheckSocketBudget(dir); err != nil {
		return nil, err
	}
	if _, err := os.Lstat(filepath.Join(dir, File)); err == nil {
		return nil, fmt.Errorf("workspace %s already exists (it has %s)", dir, File)
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	p := &Plan{Name: name, Dir: dir}
	if fi, err := os.Stat(dir); err == nil && fi.IsDir() {
		p.Adopt = true
	}
	c := flags
	if flags.Sandbox != nil {
		sb := *flags.Sandbox
		sb.Mounts = slices.Clone(sb.Mounts)
		c.Sandbox = &sb
	}
	from := map[string]string{}
	for _, k := range settingKeys {
		if getKey(&c, k) != "" {
			from[k] = flagSource(k)
		}
	}
	if p.Adopt {
		im, found, err := readDevcontainer(dir)
		switch {
		case err != nil:
			p.Warnings = append(p.Warnings, err.Error()+"; nothing is taken from it")
		case found:
			fill(&c, im.Config, from, func(string) string { return DevcontainerFile })
			p.Skipped, p.Warnings = im.Skipped, im.Warnings
		}
	}
	fill(&c, envConfig(), from, func(k string) string { return "$" + keyVar(k) })

	if HasDB(dir) {
		switch {
		case inBoxOf(root, dir):
			p.keepTmux = c.TmuxSocket == "" && UserEnv("ATL_TMUX_SOCKET") == ""
		case strings.TrimSpace(c.Repos) == "":
			return nil, &AdoptDBError{Name: name, Dir: dir}
		}
	}
	home, _ := os.UserHomeDir()
	// The repos dir has no default: it must be given, and be usable.
	if strings.TrimSpace(c.Repos) == "" {
		return nil, &ReposError{NotSet: true, Msg: "repos dir not set: pass --repos DIR, the directory that holds your git repos (or set $" + ReposVar + ")"}
	}
	r, found, err := ValidateReposDir(dir, c.Repos)
	if err != nil {
		var re *ReposError
		if errors.As(err, &re) {
			return nil, &ReposError{Path: re.Path, Msg: "repos (from " + from["repos"] + "): " + re.Msg}
		}
		return nil, err
	}
	p.ReposDir, p.ReposFound = r, found
	if rel, err := filepath.Rel(dir, r); err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		c.Repos = rel // inside the workspace: moves with it
	} else {
		c.Repos = r
	}
	if c.Sandbox != nil {
		for _, r := range c.Sandbox.Registries {
			if err := sandbox.CheckRegistry(r); err != nil {
				return nil, fmt.Errorf("sandbox.registries (from %s): %v", from["sandbox.registries"], err)
			}
		}
		for i, m := range c.Sandbox.Mounts {
			if strings.Contains(m, ":") {
				return nil, fmt.Errorf("mount %q: a path must not contain ':'", m)
			}
			if m == "~" || strings.HasPrefix(m, "~/") {
				continue // the form ATL_SANDBOX_MOUNTS takes
			}
			a, err := filepath.Abs(m)
			if err != nil {
				return nil, fmt.Errorf("mount %q: %w", m, err)
			}
			c.Sandbox.Mounts[i] = a
		}
		if c.Sandbox.empty() {
			c.Sandbox = nil
		}
	}
	if strings.Contains(c.TmuxSocket, "/") {
		return nil, fmt.Errorf("tmux_socket %q (from %s): a socket name, not a path", c.TmuxSocket, from["tmux_socket"])
	}
	if c.Harness != "" {
		h, err := harness.Get(c.Harness)
		if err != nil {
			return nil, fmt.Errorf("harness (from %s): %v", from["harness"], err)
		}
		c.Harness = string(h.Name())
	}
	if p.keepTmux {
		c.TmuxSocket = "default"
		from["tmux_socket"] = "this directory's box, whose sessions run on tmux's default server"
		p.Notes = append(p.Notes, "tmux_socket = \"default\": "+dir+" already has a database, whose sessions run on tmux's default server; "+
			"remove that line from "+File+" once none runs there (e.g. when moving to atl on the host) to use atl-"+name)
	}
	p.Config = c
	for _, k := range settingKeys {
		if v := getKey(&c, k); v != "" {
			p.Settings = append(p.Settings, PlannedSetting{Key: k, Value: showSetting(k, v, home), From: from[k]})
		}
	}
	return p, nil
}

// showSetting is value v of setting key as a Plan shows it.
func showSetting(key, v, home string) string {
	switch key {
	case "repos", "git_config":
		return abbrevHome(v, home)
	case "sandbox.mounts":
		ms := strings.Split(v, ":")
		for i, m := range ms {
			ms[i] = abbrevHome(m, home)
		}
		return strings.Join(ms, ", ")
	case "context", "sandbox.context":
		const max = 40
		if utf8.RuneCountInString(v) > max {
			return strconv.Quote(string([]rune(v)[:max])) + fmt.Sprintf("… (%d bytes)", len(v))
		}
		return strconv.Quote(v)
	}
	return v
}

// abbrevHome writes p with "~" for the home directory.
func abbrevHome(p, home string) string {
	if home == "" || home == "/" {
		return p
	}
	if p == home {
		return "~"
	}
	if rest, ok := strings.CutPrefix(p, home+string(filepath.Separator)); ok {
		return "~" + string(filepath.Separator) + rest
	}
	return p
}

// Write makes the workspace p plans: atelier.toml (refused if one exists
// by now), with a [harnesses.<name>] table for each of Agents, and
// tasks/, data/, config/, state/.
func (p *Plan) Write() error {
	var buf bytes.Buffer
	buf.WriteString("# atelier workspace " + p.Name + " (see `atl workspace` in atelier's README)\n")
	cfg := p.Config
	enabled := cfg.Enabled()
	cfg.Harnesses = nil // written below, one header line each (no [harnesses] parent)
	if err := toml.NewEncoder(&buf).Encode(cfg); err != nil {
		return err
	}
	for _, h := range harness.All() {
		if slices.Contains(enabled, h.Name()) || slices.Contains(p.Agents, h.Name()) {
			buf.WriteString("\n[harnesses." + string(h.Name()) + "]\n")
		}
	}
	if p.keepTmux {
		out := strings.Replace(buf.String(), "tmux_socket = \"default\"\n", tmuxDefaultComment+"tmux_socket = \"default\"\n", 1)
		buf.Reset()
		buf.WriteString(out)
	}
	// The database, config and logs are the user's alone; tasks holds the
	// worktrees, created like any other checkout.
	for _, d := range []string{"tasks", "data", "config", "state"} {
		perm := os.FileMode(0o700)
		if d == "tasks" {
			perm = 0o755
		}
		if err := os.MkdirAll(filepath.Join(p.Dir, d), perm); err != nil {
			return err
		}
	}
	final := filepath.Join(p.Dir, File)
	exists := fmt.Errorf("workspace %s already exists (it has %s)", p.Dir, File)
	if _, err := os.Lstat(final); err == nil {
		return exists
	}
	// Written whole and synced under a temporary name first, then published
	// under its own without replacing one there: atl killed (or the box
	// losing power) on the way leaves no partial or empty atelier.toml,
	// which would make a retry call the workspace existing, or load as the
	// defaults.
	tmp, err := os.CreateTemp(p.Dir, tmpPrefix+"*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // after the publish, only its temporary name
	_, err = writeFile(tmp, buf.Bytes())
	if err == nil {
		err = tmp.Chmod(0o644)
	}
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if err := link(tmp.Name(), final); errors.Is(err, os.ErrExist) {
		return exists
	} else if err != nil {
		// No hard links here: claim the name, then write it (a kill in
		// between leaves it empty, as before).
		if err := writeExcl(final, buf.Bytes()); errors.Is(err, os.ErrExist) {
			return exists
		} else if err != nil {
			return err
		}
	}
	// Those a killed write left.
	if old, err := filepath.Glob(filepath.Join(p.Dir, tmpPrefix+"*")); err == nil {
		for _, f := range old {
			os.Remove(f)
		}
	}
	return nil
}

// tmpPrefix starts the name of the temporary file Plan.Write writes
// atelier.toml to.
const tmpPrefix = "." + File + ".tmp"

// writeExcl creates path, which must not exist, with data, synced; on a
// failure after the create it removes it (it is ours: O_EXCL).
func writeExcl(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	_, err = writeFile(f, data)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(path)
	}
	return err
}

// writeFile writes atelier.toml's content; a var so tests can fail it.
var writeFile = (*os.File).Write

// link makes a hard link; a var so tests can fail it as a file system
// without hard links does.
var link = os.Link

// HasDB reports whether dir has a database (data/atelier.db), as the
// workspace of a devcontainer box does.
func HasDB(dir string) bool { return isFile(filepath.Join(dir, "data", "atelier.db")) }

// inBoxOf reports whether atl runs in the box of the workspace in dir: the
// user's $ATL_WORKSPACE (not one atl set, see AtlSet) is dir.
func inBoxOf(root, dir string) bool {
	v := UserEnv(Var)
	if v == "" {
		return false
	}
	sel, err := byNameOrPath(root, v, ByEnv)
	if err != nil {
		return false
	}
	if filepath.Clean(sel.Dir) == filepath.Clean(dir) {
		return true
	}
	a, err1 := os.Stat(sel.Dir)
	b, err2 := os.Stat(dir)
	return err1 == nil && err2 == nil && os.SameFile(a, b)
}

// AdoptDBError is Create's refusal to adopt a directory with a database
// (a devcontainer box's workspace) without knowing its repos: no --repos,
// no ATL_REPOS in its .devcontainer/devcontainer.json, no $ATL_REPOS.
type AdoptDBError struct{ Name, Dir string }

func (e *AdoptDBError) Error() string {
	return fmt.Sprintf("%s has a database (a devcontainer box's workspace?) and no repos were found (no ATL_REPOS in %s): adopt it with %s, "+
		"giving the box's repos and mounts (see \"Moving from a devcontainer box\" in atelier's docs/workspaces.md)", e.Dir, DevcontainerFile, adoptCommand(e.Dir))
}

// reposKnown reports whether adopting dir finds its repos without a flag:
// in its .devcontainer/devcontainer.json or the user's $ATL_REPOS.
func reposKnown(dir string) bool {
	if UserEnv("ATL_REPOS") != "" {
		return true
	}
	im, found, err := readDevcontainer(dir)
	return found && err == nil && im.Config.Repos != ""
}

// adoptCommand is the `atl workspace new` command line that adopts dir, a
// box's workspace.
func adoptCommand(dir string) string {
	return strings.TrimSuffix(newCommand(dir), "`") + " --repos DIR [--mount PATH]...`"
}

// tmuxDefaultComment precedes the tmux_socket = "default" Create writes
// when it adopts a directory with a database.
const tmuxDefaultComment = `# This directory already had a database when it was adopted, and the atl that
# used it ran its sessions on tmux's default server. Keeping atl there keeps
# them visible: on another server atl would take them for stopped and end them.
# Remove this line once no session runs on the old server (e.g. when moving to
# atl on the host); the default is atl-<name>, a tmux server of its own.
`
