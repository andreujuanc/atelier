package app

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/andreujuanc/atelier/internal/config"
	"github.com/andreujuanc/atelier/internal/harness"
	"github.com/andreujuanc/atelier/internal/sandbox"
	"github.com/andreujuanc/atelier/internal/workspace"
)

// pendingItems are s's items that are not OK, in order.
func pendingItems(s SetupStatus) []SetupItem {
	var out []SetupItem
	for _, it := range s.Items {
		if !it.OK() {
			out = append(out, it)
		}
	}
	return out
}

// setupCase is one machine SetupStatus looks at.
type setupCase struct {
	name     string
	sandbox  bool              // the sandbox is on
	docker   error             // docker version's error
	image    *ImageStatus      // the image's status (nil: ImageStatus fails)
	imageErr error             // ImageStatus's error
	onPath   []string          // binaries found with the sandbox off
	env      map[string]string // besides a clean slate
	token    bool              // a token stored by atl token
	tokenAge time.Duration     // its age
	agyLogin bool              // a login stored by atl token --agent antigravity
	tag      string            // the workspace's [sandbox] image ("": the default)
	recorded []harness.Name    // the harnesses the workspace enables ([harnesses.*]; needs wsName)
	wsName   string            // a workspace under $ATL_WORKSPACES ("": none)
	repos    string            // the repos dir: "" one with a git repo, "none" not set, "empty" one without
	check    func(*testing.T, SetupStatus)
}

// setupApp is an App over a temporary workspace (only its run dir is
// used), with docker, ImageStatus and PATH faked as c says.
func setupApp(t *testing.T, c setupCase) *App {
	t.Helper()
	for _, k := range []string{"ATL_HARNESS", "GEMINI_API_KEY", "AGY_ADC_AUTH", "CLAUDE_CODE_OAUTH_TOKEN", "ANTHROPIC_API_KEY", sandbox.InEnv} {
		t.Setenv(k, "")
		os.Unsetenv(k)
	}
	for k, v := range c.env {
		t.Setenv(k, v)
	}
	ws := t.TempDir()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	a := &App{Paths: config.Paths{Workspace: ws, StateDir: filepath.Join(ws, "state")}, Now: func() time.Time { return now }}
	switch repos := filepath.Join(t.TempDir(), "repos"); c.repos {
	case "":
		if out, err := exec.Command("git", "init", "-q", filepath.Join(repos, "api")).CombinedOutput(); err != nil {
			t.Fatalf("git init: %v\n%s", err, out)
		}
		a.Paths.Repos = repos
	case "empty":
		if err := os.MkdirAll(repos, 0o755); err != nil {
			t.Fatal(err)
		}
		a.Paths.Repos = repos
	}
	if c.sandbox {
		a.Sandbox = &sandbox.Config{Image: sandbox.DefaultImage}
		if c.tag != "" {
			a.Sandbox.Image = c.tag
		}
	}
	if c.wsName != "" {
		root := filepath.Join(ws, "root")
		t.Setenv(workspace.RootVar, root)
		a.Workspace = &workspace.Applied{Workspace: &workspace.Workspace{Name: c.wsName, Dir: filepath.Join(root, c.wsName)}}
		if err := os.MkdirAll(a.Workspace.Dir, 0o755); err != nil {
			t.Fatal(err)
		}
		toml := ""
		for _, n := range c.recorded {
			toml += "[harnesses." + string(n) + "]\n"
		}
		if err := os.WriteFile(filepath.Join(a.Workspace.Dir, workspace.File), []byte(toml), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	a.Docker = func(ctx context.Context, args ...string) (string, error) {
		if len(args) > 0 && args[0] == "version" {
			if c.docker != nil {
				return "", c.docker
			}
			return "27.3.1\n", nil
		}
		if len(args) > 1 && args[0] == "image" && args[1] == "inspect" {
			switch {
			case c.image != nil && c.image.Present:
				return c.image.ID + "\n", nil
			case c.image != nil && c.image.Err == "":
				return "", errors.New("Error: No such image: " + args[len(args)-1])
			}
			return "", errors.New("docker image inspect: it failed")
		}
		t.Errorf("unexpected docker %v", args)
		return "", errors.New("unexpected")
	}
	a.LookPath = func(file string) (string, error) {
		if slices.Contains(c.onPath, file) {
			return "/usr/bin/" + file, nil
		}
		return "", exec.ErrNotFound
	}
	if c.token {
		a.Now = func() time.Time { return now.Add(-c.tokenAge) }
		if err := a.StoreToken(storedTestToken); err != nil {
			t.Fatal(err)
		}
		a.Now = func() time.Time { return now }
	}
	if c.agyLogin {
		if err := os.MkdirAll(a.Paths.AgyAuthDir(), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(a.Paths.AgyAuthToken(), []byte(`{"token":{"refresh_token":"refresh"}}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	old := imageStatus
	t.Cleanup(func() { imageStatus = old })
	imageStatus = func(*App, context.Context) (ImageStatus, error) {
		if c.image == nil {
			return ImageStatus{}, c.imageErr
		}
		return *c.image, nil
	}
	return a
}

func itemState(s SetupStatus, id string) SetupState {
	if it := s.Item(id); it != nil {
		return it.State
	}
	return ""
}

func TestSetupStatus(t *testing.T) {
	claudeOnly := &ImageStatus{Tag: "atelier-task", Present: true, ID: "sha256:1", Harnesses: []harness.Name{harness.Claude}}
	agyOnly := &ImageStatus{Tag: "atelier-task", Present: true, ID: "sha256:2", Harnesses: []harness.Name{harness.Antigravity}}
	both := &ImageStatus{Tag: "atelier-task", Present: true, ID: "sha256:3", Harnesses: []harness.Name{harness.Claude, harness.Antigravity}}
	noImage := &ImageStatus{Tag: "atelier-task"}
	tokenEnv := map[string]string{"CLAUDE_CODE_OAUTH_TOKEN": testToken}
	cases := []setupCase{
		{name: "no docker", sandbox: true, docker: errors.New("Cannot connect to the Docker daemon at unix:///var/run/docker.sock.\nIs the docker daemon running?"),
			check: func(t *testing.T, s SetupStatus) {
				d := s.Item(SetupDocker)
				if s.Done || d == nil || d.State != SetupMissing || !d.Required || !strings.Contains(d.Text, "Cannot connect") ||
					strings.Contains(d.Text, "\n") || !strings.Contains(d.Fix, "ATL_SANDBOX=off") {
					t.Errorf("docker item %+v (done %v)", d, s.Done)
				}
				if itemState(s, SetupImage) != SetupMissing || s.ImageMissing || s.Known || s.Claude || s.Antigravity {
					t.Errorf("image without docker: %+v", s)
				}
				if s.Item(SetupToken) != nil || s.Item(SetupAgyAuth) != nil {
					t.Errorf("token or agy login without knowing the agents: %+v", s.Items)
				}
			}},
		{name: "no image", sandbox: true, image: noImage,
			check: func(t *testing.T, s SetupStatus) {
				im := s.Item(SetupImage)
				if s.Done || !s.ImageMissing || im == nil || im.State != SetupMissing || im.Key != "H" || !strings.Contains(im.Text, "not built") ||
					im.Fix != "atl image build --agents claude" {
					t.Errorf("image item %+v", im)
				}
				if itemState(s, SetupDocker) != SetupOK || !strings.Contains(s.Item(SetupDocker).Text, "27.3.1") {
					t.Errorf("docker %+v", s.Item(SetupDocker))
				}
			}},
		{name: "no image, antigravity preferred", sandbox: true, image: noImage, env: map[string]string{"ATL_HARNESS": "agy"},
			check: func(t *testing.T, s SetupStatus) {
				if im := s.Item(SetupImage); im.Fix != "atl image build --agents antigravity" {
					t.Errorf("fix %q", im.Fix)
				}
				if s.Preferred != harness.Antigravity || !s.Antigravity || s.Claude {
					t.Errorf("relevance %+v", s)
				}
				// Not known to be missing: the image is not there.
				if itemState(s, SetupHarness) != SetupOK || itemState(s, SetupAgyAuth) != SetupMissing || s.Item(SetupToken) != nil {
					t.Errorf("items %+v", s.Items)
				}
			}},
		{name: "image status fails", sandbox: true, imageErr: errors.New("docker image inspect: timeout"),
			check: func(t *testing.T, s SetupStatus) {
				if im := s.Item(SetupImage); s.Done || s.ImageMissing || im.State != SetupMissing || !strings.Contains(im.Text, "timeout") {
					t.Errorf("image %+v", im)
				}
			}},
		{name: "image error field", sandbox: true, image: &ImageStatus{Tag: "atelier-task", Err: "permission denied"},
			check: func(t *testing.T, s SetupStatus) {
				if im := s.Item(SetupImage); s.Done || s.ImageMissing || im.State != SetupMissing || !strings.Contains(im.Text, "permission denied") {
					t.Errorf("image %+v", im)
				}
			}},
		{name: "claude image, token missing", sandbox: true, image: claudeOnly,
			check: func(t *testing.T, s SetupStatus) {
				tok := s.Item(SetupToken)
				if s.Done || tok == nil || tok.State != SetupMissing || !tok.Required || tok.Key != "H" || tok.Fix != "atl harness login claude" {
					t.Errorf("token %+v", tok)
				}
				if !s.Claude || s.Antigravity || s.Item(SetupAgyAuth) != nil {
					t.Errorf("relevance %+v", s)
				}
				if h := s.Item(SetupHarness); h.State != SetupOK || !strings.Contains(h.Text, "the one installed, Claude Code") {
					t.Errorf("harness %+v", h)
				}
				if im := s.Item(SetupImage); im.State != SetupOK || im.Text != "atelier-task (shared): Claude Code" {
					t.Errorf("image %+v", im)
				}
			}},
		{name: "claude image, token in the environment", sandbox: true, image: claudeOnly, env: tokenEnv,
			check: func(t *testing.T, s SetupStatus) {
				tok := s.Item(SetupToken)
				if !s.Done || tok.State != SetupOK || !strings.Contains(tok.Text, "$CLAUDE_CODE_OAUTH_TOKEN") || strings.Contains(tok.Text, testToken) {
					t.Errorf("token %+v (done %v)", tok, s.Done)
				}
				if len(pendingItems(s)) != 0 {
					t.Errorf("pending %+v", pendingItems(s))
				}
			}},
		{name: "stored token", sandbox: true, image: claudeOnly, token: true, tokenAge: 10 * 24 * time.Hour,
			check: func(t *testing.T, s SetupStatus) {
				if tok := s.Item(SetupToken); !s.Done || tok.State != SetupOK || !strings.Contains(tok.Text, "stored by atl harness login claude on 2026-05-2") ||
					strings.Contains(tok.Text, "atl token") {
					t.Errorf("token %+v", tok)
				}
			}},
		{name: "stored token about to expire", sandbox: true, image: claudeOnly, token: true, tokenAge: 340 * 24 * time.Hour,
			check: func(t *testing.T, s SetupStatus) {
				if tok := s.Item(SetupToken); !s.Done || tok.State != SetupWarn || !strings.Contains(tok.Text, "expires by") {
					t.Errorf("token %+v (done %v)", tok, s.Done)
				}
			}},
		// Over a year old: probably expired, but it still counts as logged
		// in (as in atl harness ls and doctor), so a warning, not missing.
		{name: "stored token expired", sandbox: true, image: claudeOnly, token: true, tokenAge: 400 * 24 * time.Hour,
			check: func(t *testing.T, s SetupStatus) {
				if tok := s.Item(SetupToken); !s.Done || tok.State != SetupWarn || !strings.Contains(tok.Text, "probably expired") || tok.Key != "H" {
					t.Errorf("token %+v (done %v)", tok, s.Done)
				}
			}},
		{name: "image without claude, claude preferred", sandbox: true, image: agyOnly, env: map[string]string{"ATL_HARNESS": "claude"},
			check: func(t *testing.T, s SetupStatus) {
				h := s.Item(SetupHarness)
				if s.Done || h.State != SetupMissing || !h.Required || h.Key != "H" || !strings.Contains(h.Text, "Claude Code ($ATL_HARNESS), but the task image does not have it") ||
					!strings.Contains(h.Fix, "--agents claude,antigravity") || !strings.Contains(h.Fix, "unset $ATL_HARNESS") {
					t.Errorf("harness %+v", h)
				}
				// Claude Code is preferred: its token matters.
				if !s.Claude || itemState(s, SetupToken) != SetupMissing {
					t.Errorf("token %+v", s.Items)
				}
			}},
		{name: "agy image without key", sandbox: true, image: agyOnly,
			check: func(t *testing.T, s SetupStatus) {
				if s.Done || s.Claude || s.Item(SetupToken) != nil {
					t.Errorf("done %v, items %+v", s.Done, s.Items)
				}
				// Antigravity is the only agent: its login is required.
				a := s.Item(SetupAgyAuth)
				if a == nil || a.State != SetupMissing || !a.Required || a.Text != "not logged in — press H" || a.Key != "H" ||
					a.Fix != "atl harness login antigravity" || strings.Contains(a.Fix, "GEMINI_API_KEY") {
					t.Errorf("agy login %+v", a)
				}
				if p := pendingItems(s); len(p) != 1 || p[0].ID != SetupAgyAuth {
					t.Errorf("pending %+v", p)
				}
			}},
		{name: "agy image, login stored", sandbox: true, image: agyOnly, agyLogin: true,
			check: func(t *testing.T, s SetupStatus) {
				a := s.Item(SetupAgyAuth)
				if !s.Done || a.State != SetupOK || !strings.HasPrefix(a.Text, "stored by atl harness login antigravity on ") || strings.Contains(a.Text, "refresh") {
					t.Errorf("agy login %+v (done %v)", a, s.Done)
				}
			}},
		{name: "both, claude preferred, agy not logged in", sandbox: true, image: both, env: map[string]string{"ATL_HARNESS": "claude", "CLAUDE_CODE_OAUTH_TOKEN": testToken},
			check: func(t *testing.T, s SetupStatus) {
				a := s.Item(SetupAgyAuth)
				if !s.Done || a.State != SetupWarn || a.Required || a.Key != "H" {
					t.Errorf("agy login %+v (done %v)", a, s.Done)
				}
			}},
		{name: "agy image with key", sandbox: true, image: agyOnly, env: map[string]string{"GEMINI_API_KEY": "AIza-secret"},
			check: func(t *testing.T, s SetupStatus) {
				a := s.Item(SetupAgyAuth)
				if a.State != SetupOK || strings.Contains(a.Text, "AIza-secret") || len(pendingItems(s)) != 0 {
					t.Errorf("agy login %+v", a)
				}
			}},
		{name: "both, antigravity preferred, no token", sandbox: true, image: both, env: map[string]string{"ATL_HARNESS": "antigravity"}, agyLogin: true,
			check: func(t *testing.T, s SetupStatus) {
				tok := s.Item(SetupToken)
				if !s.Done || tok == nil || tok.Required || tok.State != SetupWarn || !strings.Contains(tok.Text, "only Claude Code sessions") {
					t.Errorf("token %+v (done %v)", tok, s.Done)
				}
				if h := s.Item(SetupHarness); h.State != SetupOK || h.Text != "Antigravity ($ATL_HARNESS), preselected for new sessions" || !strings.Contains(h.Fix, "change or unset $ATL_HARNESS") {
					t.Errorf("harness %+v", h)
				}
				if got := HarnessList(s.BuildHarnesses()); got != "claude,antigravity" {
					t.Errorf("build harnesses %s", got)
				}
			}},
		{name: "both, none preferred", sandbox: true, image: both, env: tokenEnv,
			check: func(t *testing.T, s SetupStatus) {
				if h := s.Item(SetupHarness); !s.Done || h.State != SetupOK || !strings.Contains(h.Text, "each new session asks") {
					t.Errorf("harness %+v", h)
				}
			}},
		{name: "unknown preference", sandbox: true, image: claudeOnly, env: map[string]string{"ATL_HARNESS": "gemini", "CLAUDE_CODE_OAUTH_TOKEN": testToken},
			check: func(t *testing.T, s SetupStatus) {
				if h := s.Item(SetupHarness); s.Done || h.State != SetupMissing || h.Key != "H" || !strings.Contains(h.Text, "gemini") {
					t.Errorf("harness %+v", h)
				}
			}},
		{name: "no image, harnesses enabled, in a workspace", sandbox: true, image: noImage, wsName: "alpha",
			recorded: []harness.Name{harness.Antigravity, harness.Claude},
			check: func(t *testing.T, s SetupStatus) {
				if im := s.Item(SetupImage); im.Fix != "atl -w alpha image build" || im.Key != "H" ||
					!strings.Contains(im.Text, "atelier-task-alpha is not built") {
					t.Errorf("image %+v", im)
				}
				if !slices.Equal(s.Enabled, []harness.Name{harness.Claude, harness.Antigravity}) || s.SharedImage || !s.Managed || !s.ImageMissing || s.Atl != "atl -w alpha" ||
					s.Legacy || !strings.HasPrefix(s.Image, "atelier-task-alpha") {
					t.Errorf("status %+v", s)
				}
			}},
		{name: "image has claude, agy enabled", sandbox: true, image: claudeOnly, wsName: "gamma", recorded: []harness.Name{harness.Antigravity}, env: tokenEnv,
			check: func(t *testing.T, s SetupStatus) {
				if got := HarnessList(s.BuildHarnesses()); got != "claude,antigravity" {
					t.Errorf("build harnesses %s: the image's and the enabled", got)
				}
				if im := s.Item(SetupImage); im.State != SetupWarn || !strings.Contains(im.Text, "Antigravity enabled, rebuild needed") || im.Fix != "atl -w gamma image build" {
					t.Errorf("image %+v", im)
				}
			}},
		{name: "token fix names the workspace", sandbox: true, image: claudeOnly, wsName: "beta",
			check: func(t *testing.T, s SetupStatus) {
				if tok := s.Item(SetupToken); tok.Fix != "atl -w beta harness login claude" {
					t.Errorf("token %+v", tok)
				}
			}},
		{name: "custom image", sandbox: true, tag: "corp/dev:1", wsName: "alpha", env: map[string]string{"ATL_HARNESS": "antigravity"},
			image: &ImageStatus{Tag: "corp/dev:1", Present: true, ID: "sha256:custom-" + t.Name(), Harnesses: []harness.Name{harness.Claude}},
			check: func(t *testing.T, s SetupStatus) {
				im := s.Item(SetupImage)
				if !s.CustomImage || s.ImageMissing || s.SharedImage || im.Key != "" || im.Text != "custom image corp/dev:1: atl doesn't build it; it has Claude Code" ||
					strings.Contains(im.Fix, "image build") {
					t.Errorf("image %+v (%+v)", im, s)
				}
				if h := s.Item(SetupHarness); h.Key != "H" || strings.Contains(h.Fix, "image build") {
					t.Errorf("harness %+v", h)
				}
			}},
		{name: "default image not labelled", sandbox: true, image: &ImageStatus{Tag: "atelier-task", Present: true, ID: "sha256:old-" + t.Name(),
			Harnesses: []harness.Name{harness.Claude}}, env: tokenEnv,
			check: func(t *testing.T, s SetupStatus) {
				if im := s.Item(SetupImage); s.CustomImage || im.Key != "H" {
					t.Errorf("atelier-task without the label is atl's to rebuild: %+v", im)
				}
			}},
		{name: "harness from the environment", sandbox: true, image: both, wsName: "alpha", env: map[string]string{"ATL_HARNESS": "claude", "CLAUDE_CODE_OAUTH_TOKEN": testToken},
			check: func(t *testing.T, s SetupStatus) {
				// A workspace without settings: $ATL_HARNESS counts as atelier.toml's.
				if s.PreferredFrom != "atelier.toml" || strings.Contains(s.Item(SetupHarness).Fix, "unset") {
					t.Errorf("from %q", s.PreferredFrom)
				}
			}},
		{name: "repos dir not set", onPath: []string{"claude"}, repos: "none",
			check: func(t *testing.T, s SetupStatus) {
				it := s.Item(SetupRepos)
				if s.Done || it == nil || s.Items[0].ID != SetupRepos || it.State != SetupMissing || !it.Required || it.Key != "R" ||
					!strings.Contains(it.Text, "not set") || !strings.Contains(it.Fix, "R in the TUI") {
					t.Errorf("repos %+v (done %v)", it, s.Done)
				}
			}},
		{name: "repos dir without repos", onPath: []string{"claude"}, repos: "empty",
			check: func(t *testing.T, s SetupStatus) {
				if it := s.Item(SetupRepos); s.Done || it.State != SetupMissing || !strings.Contains(it.Text, "has no git repos in it") {
					t.Errorf("repos %+v (done %v)", it, s.Done)
				}
			}},
		{name: "sandbox off, claude on PATH", onPath: []string{"claude"},
			check: func(t *testing.T, s SetupStatus) {
				if !s.Done || s.Sandbox || s.Item(SetupDocker) != nil || s.Item(SetupImage) != nil || s.Item(SetupToken) != nil {
					t.Errorf("sandbox off: %+v", s)
				}
				if ag := s.Item(SetupAgents); ag.State != SetupOK || ag.Text != "on PATH: Claude Code (claude)" {
					t.Errorf("agents %+v", ag)
				}
				if itemState(s, SetupSandbox) != SetupOK {
					t.Errorf("sandbox item %+v", s.Items)
				}
			}},
		{name: "sandbox off, nothing on PATH",
			check: func(t *testing.T, s SetupStatus) {
				if ag := s.Item(SetupAgents); s.Done || ag.State != SetupMissing || !strings.Contains(ag.Fix, "install") {
					t.Errorf("agents %+v", ag)
				}
			}},
		{name: "sandbox off, antigravity preferred but only claude", onPath: []string{"claude"}, env: map[string]string{"ATL_HARNESS": "agy"},
			check: func(t *testing.T, s SetupStatus) {
				h := s.Item(SetupHarness)
				if s.Done || h.State != SetupMissing || !strings.Contains(h.Text, "PATH does not have it") || h.Key != "H" {
					t.Errorf("harness %+v", h)
				}
				if s.Item(SetupAgyAuth) != nil {
					t.Errorf("agy login with the sandbox off: %+v", s.Items)
				}
			}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			a := setupApp(t, c)
			s := a.SetupStatus(context.Background())
			for _, it := range s.Items {
				if it.Name == "" || it.Text == "" || strings.ContainsAny(it.Text, "\n\r") {
					t.Errorf("item %+v: needs a name and one line of text", it)
				}
			}
			c.check(t, s)
		})
	}
}

// Inside a task container there is nothing to set up.
func TestSetupStatusInside(t *testing.T) {
	a := setupApp(t, setupCase{sandbox: true})
	t.Setenv(sandbox.InEnv, "x")
	if s := a.SetupStatus(context.Background()); !s.Done || len(s.Items) != 0 {
		t.Errorf("inside: %+v", s)
	}
}

// A daemon that does not answer is given up on: SetupStatus returns.
func TestSetupStatusDockerHangs(t *testing.T) {
	a := setupApp(t, setupCase{sandbox: true})
	a.Docker = func(ctx context.Context, args ...string) (string, error) {
		<-ctx.Done()
		return "", ctx.Err()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	done := make(chan SetupStatus, 1)
	go func() { done <- a.SetupStatus(ctx) }()
	select {
	case s := <-done:
		if s.Done || itemState(s, SetupDocker) != SetupMissing {
			t.Errorf("hung docker: %+v", s)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("SetupStatus waited for a hung docker")
	}
}

// The agents of an image are asked once per image ID: the next call only
// inspects the image, and a new ID (a rebuild) is asked again. A probe
// that failed is not remembered; a built image whose agents cannot be told
// only warns.
func TestSetupStatusImageCache(t *testing.T) {
	img := &ImageStatus{Tag: "atelier-task", Present: true, ID: "sha256:cache-" + t.Name(), Harnesses: []harness.Name{harness.Claude}}
	a := setupApp(t, setupCase{sandbox: true, image: img, env: map[string]string{"CLAUDE_CODE_OAUTH_TOKEN": testToken}})
	calls := 0
	inner := imageStatus
	imageStatus = func(a *App, ctx context.Context) (ImageStatus, error) {
		calls++
		return inner(a, ctx)
	}
	for i := 0; i < 3; i++ {
		if s := a.SetupStatus(context.Background()); !s.Done || !slices.Equal(s.Installed, []harness.Name{harness.Claude}) {
			t.Fatalf("call %d: %+v", i, s)
		}
	}
	if calls != 1 {
		t.Errorf("ImageStatus called %d times for one image", calls)
	}
	img.ID, img.Harnesses = "sha256:cache2-"+t.Name(), []harness.Name{harness.Claude, harness.Antigravity}
	if s := a.SetupStatus(context.Background()); calls != 2 || !s.Antigravity {
		t.Errorf("rebuilt image: %d calls, %+v", calls, s)
	}
	img.ID, img.Harnesses, img.Err = "sha256:cache3-"+t.Name(), nil, "ask the image for its agent CLIs: exit status 125"
	for i := 0; i < 2; i++ {
		s := a.SetupStatus(context.Background())
		if im := s.Item(SetupImage); im.State != SetupWarn || !strings.Contains(im.Text, "exit status 125") || !s.Done || s.Known {
			t.Errorf("probe failed: %+v", s)
		}
	}
	if calls != 4 {
		t.Errorf("a failed probe was remembered: %d calls", calls)
	}
}

// ImageAgents (imageInfo): not built; built with its agents (atl's, or
// custom when another tag lacks atl's label: the default tag never is);
// a probe that fails is an error.
func TestImageAgents(t *testing.T) {
	for _, c := range []struct {
		name, tag, inspect, label, probe string
		probeErr                         error
		want                             ImageInfo
		wantErr                          bool
	}{
		{name: "not built", tag: "atelier-task", inspect: "nosuch"},
		{name: "atl's", tag: "atelier-task", inspect: "sha256:ia1-" + t.Name(), label: "1", probe: "claude\nagy\n",
			want: ImageInfo{Present: true, Agents: []harness.Name{harness.Claude, harness.Antigravity}}},
		{name: "default without label", tag: "atelier-task", inspect: "sha256:ia2-" + t.Name(), probe: "claude\n",
			want: ImageInfo{Present: true, Agents: []harness.Name{harness.Claude}}},
		{name: "custom", tag: "corp/dev", inspect: "sha256:ia3-" + t.Name(), probe: "agy\n",
			want: ImageInfo{Present: true, Agents: []harness.Name{harness.Antigravity}, Custom: true}},
		{name: "probe fails", tag: "atelier-task", inspect: "sha256:ia4-" + t.Name(), label: "1", probeErr: errors.New("exit status 125"),
			want: ImageInfo{Present: true}, wantErr: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			run := func(ctx context.Context, args ...string) (string, error) {
				switch {
				case len(args) > 3 && args[0] == "image" && args[1] == "inspect" && args[3] == "{{.Id}}":
					if c.inspect == "nosuch" {
						return "", errors.New("Error: No such image: " + c.tag)
					}
					return c.inspect + "\n", nil
				case len(args) > 1 && args[0] == "image" && args[1] == "inspect":
					return c.label + "\n", nil
				case len(args) > 0 && args[0] == "run":
					return c.probe, c.probeErr
				}
				t.Errorf("unexpected docker %v", args)
				return "", errors.New("unexpected")
			}
			got, err := imageInfo(context.Background(), run, c.tag)
			if (err != nil) != c.wantErr || got.Present != c.want.Present || got.Custom != c.want.Custom || !slices.Equal(got.Agents, c.want.Agents) {
				t.Errorf("got %+v, %v; want %+v", got, err, c.want)
			}
		})
	}
}
