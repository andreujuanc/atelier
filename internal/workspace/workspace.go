// Package workspace finds, loads, creates and applies atelier workspaces: a
// directory $ATL_WORKSPACES/<name>/ with an atelier.toml in it (see
// docs/WORKSPACES.md). Applying one sets environment variables in atl's own
// process; the rest of atl, and every process it starts, reads those.
package workspace

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/andreujuanc/atelier/internal/atomicfile"
	"github.com/andreujuanc/atelier/internal/config"
	"github.com/andreujuanc/atelier/internal/harness"
	"github.com/andreujuanc/atelier/internal/learn"
	"github.com/andreujuanc/atelier/internal/sandbox"
)

// Environment variables and the marker file.
const (
	RootVar = "ATL_WORKSPACES" // the workspaces root
	Var     = "ATL_WORKSPACE"  // the workspace atl runs in (a name or an absolute path)
	// VarsVar records the variables atl set itself when it applied a
	// workspace (not the user's), as NAME=<hash of the value>,
	// comma-separated (see AtlSet).
	VarsVar = "ATL_WORKSPACE_VARS"
	File    = "atelier.toml"
)

var nameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)

// CheckName returns an error unless name is a valid workspace name.
func CheckName(name string) error {
	if !nameRE.MatchString(name) {
		return fmt.Errorf("invalid workspace name %q (lowercase letters, digits, '-' and '_', starting with a letter or digit, at most 32)", name)
	}
	return nil
}

// Root returns the workspaces root: $ATL_WORKSPACES, else
// ~/atelier/workspaces ("~" expanded, made absolute). It need not exist.
func Root() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home directory: %w", err)
	}
	v := config.ExpandHome(os.Getenv(RootVar), home)
	if v == "" {
		v = filepath.Join(home, "atelier", "workspaces")
	}
	abs, err := filepath.Abs(v)
	if err != nil {
		return "", fmt.Errorf("resolve $%s (%q): %w", RootVar, v, err)
	}
	return abs, nil
}

// Entry is a directory under the root.
type Entry struct {
	Name string
	Dir  string
	// Workspace is true when Dir has an atelier.toml.
	Workspace bool
}

// List returns the directories under root whose names are valid workspace
// names, sorted by name, marking those with an atelier.toml. A missing root
// yields none.
func List(root string) ([]Entry, error) {
	des, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []Entry
	for _, de := range des {
		if CheckName(de.Name()) != nil {
			continue
		}
		dir := filepath.Join(root, de.Name())
		if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
			continue
		}
		e := Entry{Name: de.Name(), Dir: dir}
		if fi, err := os.Stat(filepath.Join(dir, File)); err == nil && fi.Mode().IsRegular() {
			e.Workspace = true
		}
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// names returns the names of the workspaces (with atelier.toml) under root.
func names(root string) []string {
	es, _ := List(root)
	var names []string
	for _, e := range es {
		if e.Workspace {
			names = append(names, e.Name)
		}
	}
	return names
}

// Config is atelier.toml. Every key is optional.
type Config struct {
	Repos      string         `toml:"repos,omitempty"`
	GitConfig  string         `toml:"git_config,omitempty"`
	Context    string         `toml:"context,omitempty"`
	TmuxSocket string         `toml:"tmux_socket,omitempty"`
	Sandbox    *SandboxConfig `toml:"sandbox,omitempty"`
	// Harness is the agent CLI new sessions run in (a harness name or
	// alias; "": detected, see docs/harness.md).
	Harness string `toml:"harness,omitempty"`
	// Learn is the [learn] table: learn.Defaults with the keys it sets
	// (validated); nil without the table.
	Learn *learn.Config `toml:"learn,omitempty"`
	// Harnesses are the [harnesses.<name>] tables: a table's presence
	// enables the harness, i.e. builds it into the workspace's own task
	// image (docs/harness.md). Keyed as written (a name or alias,
	// validated); Enabled reads them.
	Harnesses map[string]HarnessConfig `toml:"harnesses,omitempty"`
}

// HarnessConfig is one [harnesses.<name>] table: its presence enables the
// harness, its keys (model, args, env) are the harness's settings, applied
// when a session launches (harness.Settings).
type HarnessConfig = harness.Settings

// Settings returns harness n's settings, its [harnesses.<name>] table's
// keys (by any alias: ReadConfig refuses two tables for one harness);
// none without a table.
func (c Config) Settings(n harness.Name) harness.Settings {
	for k, s := range c.Harnesses {
		if h, err := harness.Get(k); err == nil && h.Name() == n {
			return s
		}
	}
	return harness.Settings{}
}

// Enabled returns the harnesses c's [harnesses.*] tables enable, in
// harness.All's order (an alias counts as its harness); nil for none.
func (c Config) Enabled() []harness.Name {
	var out []harness.Name
	for _, h := range harness.All() {
		for k := range c.Harnesses {
			if g, err := harness.Get(k); err == nil && g.Name() == h.Name() {
				out = append(out, h.Name())
				break
			}
		}
	}
	return out
}

// Image is the task image atl builds for the workspace name in dir:
// sandbox.DefaultImage-<ImageSuffix> ("atelier-task-<name>" for a
// workspace under the root), the shared sandbox.DefaultImage without a
// workspace (name "").
func Image(name, dir string) string {
	if name == "" {
		return sandbox.DefaultImage
	}
	return sandbox.DefaultImage + "-" + ImageSuffix(name, dir)
}

// NewImage is Image of a workspace name created under Root() (atl
// workspace new), before it exists.
func NewImage(name string) string {
	root, _ := Root()
	return Image(name, filepath.Join(root, name))
}

// ImageSuffix names workspace name (in dir) in its task image and in the
// image's image.WorkspaceLabel: the name itself for a workspace directly
// under Root() whose name is a valid Docker path component (unique there:
// one directory per name); else the name made one (lowercase alphanumeric
// runs joined by "-", at most 32 characters, "ws" if none is left) plus
// "-" and a short hash of dir, so that a workspace given by path, or with
// a name like "foo-" that is no Docker name, neither breaks the tag nor
// shares another's. Both dir and Root() are compared and hashed with
// symlinks resolved (as underRoot does), so the name does not depend on
// how the workspace was selected.
func ImageSuffix(name, dir string) string {
	dir = resolvePath(dir)
	if root, err := Root(); err == nil && filepath.Dir(dir) == resolvePath(root) && filepath.Base(dir) == name && dockerComponent.MatchString(name) {
		return name
	}
	parts := strings.FieldsFunc(strings.ToLower(name), func(r rune) bool { return (r < 'a' || r > 'z') && (r < '0' || r > '9') })
	s := strings.Join(parts, "-")
	if len(s) > 32 {
		s = strings.TrimRight(s[:32], "-")
	}
	if s == "" {
		s = "ws"
	}
	sum := sha256.Sum256([]byte(dir))
	return s + "-" + hex.EncodeToString(sum[:])[:6]
}

// resolvePath is path absolute, cleaned and with symlinks resolved; a
// path that does not exist yet (atl workspace new) has its parent
// resolved.
func resolvePath(path string) string {
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	if p, err := filepath.EvalSymlinks(path); err == nil {
		return p
	}
	if p, err := filepath.EvalSymlinks(filepath.Dir(path)); err == nil {
		return filepath.Join(p, filepath.Base(path))
	}
	return filepath.Clean(path)
}

// dockerComponent is the grammar of a path component of a Docker image
// name (distribution's reference package).
var dockerComponent = regexp.MustCompile(`^[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*$`)

// SandboxConfig is atelier.toml's [sandbox] table.
type SandboxConfig struct {
	Image   string   `toml:"image,omitempty"`
	Mounts  []string `toml:"mounts,omitempty"`
	Context string   `toml:"context,omitempty"`
	// Registries are the registries tasks may pull from besides the
	// default ones (sandbox.DefaultRegistries).
	Registries []string `toml:"registries,omitempty"`
}

func (s *SandboxConfig) empty() bool {
	return s == nil || (s.Image == "" && len(s.Mounts) == 0 && s.Context == "" && len(s.Registries) == 0)
}

// ReadConfig reads dir/atelier.toml strictly: unknown keys are an error.
func ReadConfig(dir string) (Config, error) {
	path := filepath.Join(dir, File)
	var c Config
	data, err := os.ReadFile(path)
	if err != nil {
		return c, err
	}
	def := learn.Defaults()
	c.Learn = &def // decoded into: the keys [learn] sets replace the defaults
	md, err := toml.Decode(string(data), &c)
	if !md.IsDefined("learn") {
		c.Learn = nil
	}
	if err != nil {
		return c, fmt.Errorf("parse %s: %w", path, err)
	}
	if und := md.Undecoded(); len(und) > 0 {
		keys := make([]string, len(und))
		for i, k := range und {
			keys[i] = k.String()
		}
		return c, fmt.Errorf("%s: unknown keys: %s", path, strings.Join(keys, ", "))
	}
	if strings.Contains(c.TmuxSocket, "/") {
		return c, fmt.Errorf("%s: tmux_socket %q: a socket name, not a path", path, c.TmuxSocket)
	}
	if c.Harness != "" {
		if _, err := harness.Get(c.Harness); err != nil {
			return c, fmt.Errorf("%s: harness: %v", path, err)
		}
	}
	seen := map[harness.Name]string{}
	for _, k := range slices.Sorted(maps.Keys(c.Harnesses)) {
		h, err := harness.Get(k)
		if err != nil {
			return c, fmt.Errorf("%s: [harnesses.%s]: %v", path, k, err)
		}
		if other, ok := seen[h.Name()]; ok {
			return c, fmt.Errorf("%s: [harnesses.%s] and [harnesses.%s] are both %s: keep one", path, other, k, harness.Label(h.Name()))
		}
		seen[h.Name()] = k
		if err := harness.CheckSettings(h, c.Harnesses[k]); err != nil {
			se := &SettingsError{Dir: dir, Path: path, Table: k}
			if !errors.As(err, &se.SettingError) {
				return c, fmt.Errorf("%s: [harnesses.%s]: %v", path, k, err)
			}
			return c, se
		}
	}
	if c.Sandbox != nil {
		for _, m := range c.Sandbox.Mounts {
			if m == "" || strings.Contains(m, ":") {
				return c, fmt.Errorf("%s: sandbox.mounts: %q: empty or contains ':'", path, m)
			}
		}
		for _, r := range c.Sandbox.Registries {
			if err := sandbox.CheckRegistry(r); err != nil {
				return c, fmt.Errorf("%s: sandbox.registries: %v", path, err)
			}
		}
	}
	if c.Learn != nil {
		if err := c.Learn.Validate(); err != nil {
			return c, fmt.Errorf("%s: %v", path, err)
		}
	}
	return c, nil
}

// SettingsError is ReadConfig's (and so Load's) refusal of a harness
// setting written in the file by hand, atl harness config having refused
// it. As every atl command reads the file, it says how to remove it
// first; atl harness config itself edits the file without ReadConfig then
// (UncheckedSettings), so that atl can repair what it refuses.
type SettingsError struct {
	Dir, Path string // the workspace and its atelier.toml
	Table     string // the [harnesses.<Table>] it is in (a harness name or alias)
	*harness.SettingError
}

func (e *SettingsError) Error() string {
	return fmt.Sprintf("[harnesses.%s] %s: remove it from %s (by hand, or with atl harness config %s --unset %s): %v",
		e.Table, e.Setting, e.Path, e.Table, e.Setting, e.Err)
}

// UncheckedSettings returns harness n's settings in dir/atelier.toml as
// they are written, without ReadConfig's checks (but the file's syntax):
// what atl harness config edits when ReadConfig refuses one of them
// (SettingsError).
func UncheckedSettings(dir string, n harness.Name) (harness.Settings, error) {
	path := filepath.Join(dir, File)
	data, err := os.ReadFile(path)
	if err != nil {
		return harness.Settings{}, err
	}
	var c Config
	if _, err := toml.Decode(string(data), &c); err != nil {
		return harness.Settings{}, fmt.Errorf("parse %s: %w", path, err)
	}
	return c.Settings(n), nil
}

// Source says where a setting's value came from.
type Source string

const (
	FromEnv     Source = "env"
	FromFile    Source = File
	FromDefault Source = "default"
)

// Setting is one value a workspace sets in the environment.
type Setting struct {
	Key    string // the atelier.toml key ("repos", "sandbox.image", ...)
	Var    string // the environment variable
	Value  string // "" when unset
	Source Source // "" when unset
}

// Workspace is a loaded workspace.
type Workspace struct {
	Name   string
	Dir    string // absolute
	Config Config
	// Settings are the values from atelier.toml and the defaults, in the
	// order of the design's table, before the environment is consulted.
	Settings []Setting
}

// NotWorkspaceError is returned by Load for a directory without
// atelier.toml.
type NotWorkspaceError struct{ Name, Dir string }

func (e *NotWorkspaceError) Error() string {
	if root, err := Root(); err == nil && HasDB(e.Dir) && !inBoxOf(root, e.Dir) && !reposKnown(e.Dir) {
		return fmt.Sprintf("%s is not a workspace (no %s) and has a database (a devcontainer box's workspace?): adopt it with %s, "+
			"giving the box's repos and mounts (see \"Moving from a devcontainer box\" in atelier's docs/workspaces.md)", e.Dir, File, adoptCommand(e.Dir))
	}
	return fmt.Sprintf("%s is not a workspace (no %s): adopt it with %s", e.Dir, File, newCommand(e.Dir))
}

// newCommand is the `atl workspace new` command line that makes dir.
func newCommand(dir string) string {
	name := filepath.Base(dir)
	if root, err := Root(); err == nil && filepath.Dir(dir) != root {
		return "`" + RootVar + "=" + filepath.Dir(dir) + " atl workspace new " + name + "`"
	}
	return "`atl workspace new " + name + "`"
}

// Load reads the workspace in dir (absolute); its name is dir's base name.
func Load(dir string) (*Workspace, error) {
	name := filepath.Base(dir)
	fi, err := os.Stat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("workspace %s does not exist: create it with %s", dir, newCommand(dir))
	}
	if err != nil {
		return nil, err
	}
	if !fi.IsDir() {
		return nil, fmt.Errorf("workspace %s is not a directory", dir)
	}
	c, err := ReadConfig(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, &NotWorkspaceError{Name: name, Dir: dir}
	}
	if err != nil {
		return nil, err
	}
	home, _ := os.UserHomeDir()
	path := func(p string) string {
		p = config.ExpandHome(p, home)
		if !filepath.IsAbs(p) {
			p = filepath.Join(dir, p)
		}
		return filepath.Clean(p)
	}
	ws := &Workspace{Name: name, Dir: dir, Config: c}
	// Added in settingDefs order, each with its variable from there.
	add := func(key, value string, src Source) {
		if value == "" {
			src = ""
		}
		ws.Settings = append(ws.Settings, Setting{Key: key, Var: keyVar(key), Value: value, Source: src})
	}
	// No default: without repos (and $ATL_REPOS) atl asks for it, or
	// refuses to run (CheckRepos).
	if c.Repos != "" {
		add("repos", path(c.Repos), FromFile)
	} else {
		add("repos", "", "")
	}
	switch def := filepath.Join(dir, "gitconfig"); {
	case c.GitConfig != "":
		add("git_config", path(c.GitConfig), FromFile)
	case isFile(def):
		add("git_config", def, FromDefault)
	default:
		add("git_config", "", "")
	}
	add("context", c.Context, FromFile)
	if c.TmuxSocket != "" {
		add("tmux_socket", c.TmuxSocket, FromFile)
	} else {
		add("tmux_socket", defaultSocket(dir), FromDefault)
	}
	add("harness", c.Harness, FromFile)
	sb := c.Sandbox
	if sb == nil {
		sb = &SandboxConfig{}
	}
	add("sandbox.image", sb.Image, FromFile)
	add("sandbox.mounts", strings.Join(sb.Mounts, ":"), FromFile)
	add("sandbox.context", sb.Context, FromFile)
	add("sandbox.registries", strings.Join(sb.Registries, ","), FromFile)
	return ws, nil
}

// defaultSocket is the default tmux_socket of the workspace in dir:
// atl-<name>, and a hash of dir after it when dir is not directly under the
// root (so that it does not take the server of the root's <name>).
func defaultSocket(dir string) string {
	name := filepath.Base(dir)
	if root, err := Root(); err == nil {
		if filepath.Dir(dir) == root {
			return "atl-" + name
		}
		r, err1 := filepath.EvalSymlinks(root)
		d, err2 := filepath.EvalSymlinks(filepath.Dir(dir))
		if err1 == nil && err2 == nil && r == d {
			return "atl-" + name
		}
	}
	return "atl-" + name + "-" + valueHash(dir)[:6]
}

// settingDefs are atelier.toml's settings, in the order of the design's
// table (and of Settings), each with its environment variable: the one
// list settingKeys, settingVars and keyVar come from.
var settingDefs = []struct{ key, env string }{
	{"repos", ReposVar},
	{"git_config", "GIT_CONFIG_GLOBAL"},
	{"context", "ATL_CONTEXT"},
	{"tmux_socket", "ATL_TMUX_SOCKET"},
	{"harness", harness.EnvVar},
	{"sandbox.image", "ATL_SANDBOX_IMAGE"},
	{"sandbox.mounts", sandbox.MountsVar},
	{"sandbox.context", "ATL_SANDBOX_CONTEXT"},
	{"sandbox.registries", sandbox.RegistriesVar},
}

// settingKeys are atelier.toml's keys, in Settings order.
var settingKeys = settingField(func(key, _ string) string { return key })

// settingVars are the variables of the settings, in Settings order.
var settingVars = settingField(func(_, env string) string { return env })

// settingField is f of each of settingDefs.
func settingField(f func(key, env string) string) []string {
	out := make([]string, len(settingDefs))
	for i, d := range settingDefs {
		out[i] = f(d.key, d.env)
	}
	return out
}

// keyVar is the environment variable of setting key ("" for no setting).
func keyVar(key string) string {
	for _, d := range settingDefs {
		if d.key == key {
			return d.env
		}
	}
	return ""
}

// WindowEnv is what atl gives every tmux window it creates (tmux -e), so
// that the window has this process's workspace even on a tmux server
// started with another environment: $ATL_WORKSPACE, $ATL_WORKSPACE_VARS
// and every setting's variable, "" when unset; but GIT_CONFIG_GLOBAL only
// when set (set and empty, git would read no global config at all).
func WindowEnv() map[string]string {
	env := map[string]string{Var: os.Getenv(Var), VarsVar: os.Getenv(VarsVar)}
	for _, k := range settingVars {
		v := os.Getenv(k)
		if v == "" && k == "GIT_CONFIG_GLOBAL" {
			continue
		}
		env[k] = v
	}
	return env
}

func isFile(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.Mode().IsRegular()
}

// checkSocketBudget returns an error when the gate socket of a task in
// workspace dir (<dir>/run/<12 chars>/docker.sock) would not fit in a unix
// socket path.
func checkSocketBudget(dir string) error {
	sock := sandbox.SocketPath(config.Paths{Workspace: dir}.RunDir("x"))
	if len(sock) > sandbox.MaxSocketPath {
		return fmt.Errorf("workspace path %s is too long: a task's gate socket there (%s) would be %d bytes, more than the %d a unix socket path can have; use a shorter name or $%s",
			dir, sock, len(sock), sandbox.MaxSocketPath, RootVar)
	}
	return nil
}

// lastFile, in the root, holds the name of the workspace whose TUI was
// opened last (the selector preselects it).
const lastFile = ".last"

// Last returns the name recorded by SaveLast in root, "" if none or it is
// not a valid name.
func Last(root string) string {
	data, err := os.ReadFile(filepath.Join(root, lastFile))
	if err != nil {
		return ""
	}
	name := strings.TrimSpace(string(data))
	if CheckName(name) != nil {
		return ""
	}
	return name
}

// SaveLast records name as the last workspace opened in root (an existing
// directory: it is not created). Errors are the caller's to ignore.
func SaveLast(root, name string) error {
	if err := CheckName(name); err != nil {
		return err
	}
	if fi, err := os.Stat(root); err != nil || !fi.IsDir() {
		return fmt.Errorf("workspaces root %s is not a directory", root)
	}
	return atomicfile.Write(filepath.Join(root, lastFile), []byte(name+"\n"), 0o600)
}
