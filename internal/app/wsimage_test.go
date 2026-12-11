package app

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/andreujuanc/atelier/internal/harness"
	"github.com/andreujuanc/atelier/internal/image"
	"github.com/andreujuanc/atelier/internal/model"
	"github.com/andreujuanc/atelier/internal/sandbox"
	"github.com/andreujuanc/atelier/internal/workspace"
)

// wsRoots is each test's workspaces root (wsRoot).
var wsRoots sync.Map // *testing.T → string

// wsRoot points $ATL_WORKSPACES at a root of t's own, once per test.
func wsRoot(t *testing.T) string {
	t.Helper()
	if v, ok := wsRoots.Load(t); ok {
		return v.(string)
	}
	root := t.TempDir()
	t.Setenv(workspace.RootVar, root)
	wsRoots.Store(t, root)
	t.Cleanup(func() { wsRoots.Delete(t) })
	return root
}

// wsApp is an App in workspace name (under t's wsRoot), whose
// atelier.toml is toml, with docker f.
func wsApp(t *testing.T, name, toml string, f *imageDocker) *App {
	t.Helper()
	dir := filepath.Join(wsRoot(t), name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, workspace.File), []byte(toml), 0o644); err != nil {
		t.Fatal(err)
	}
	a := &App{Docker: f.run, Out: io.Discard, Sandbox: &sandbox.Config{Image: sandbox.DefaultImage}}
	a.Workspace = &workspace.Applied{Workspace: &workspace.Workspace{Name: name, Dir: dir}}
	a.Paths.Workspace, a.Paths.StateDir = dir, filepath.Join(dir, "state")
	return a
}

// TestWorkspaceImage: a custom image as set (but not one that names the
// own image); without a workspace the shared image; else the workspace's
// own, but the shared one (legacy) while the own is not built and the
// shared is; docker failing is an error, never a guess.
func TestWorkspaceImage(t *testing.T) {
	ctx := context.Background()
	t.Setenv("ATL_SANDBOX_IMAGE", "")
	root := wsRoot(t)
	own := sandbox.DefaultImage + "-alpha"
	for _, c := range []struct {
		name, ws, custom string
		images           []string
		down             bool
		want             string
		legacy, managed  bool
		err              string
	}{
		{name: "no workspace", images: []string{sandbox.DefaultImage}, want: sandbox.DefaultImage},
		{name: "own built", ws: "alpha", images: []string{own, sandbox.DefaultImage}, want: own, managed: true},
		{name: "legacy", ws: "alpha", images: []string{sandbox.DefaultImage}, want: sandbox.DefaultImage, legacy: true, managed: true},
		{name: "neither built", ws: "alpha", want: own, managed: true},
		{name: "custom", ws: "alpha", custom: "corp/dev:1", images: []string{sandbox.DefaultImage}, want: "corp/dev:1"},
		{name: "[sandbox] image is the own one", ws: "alpha", custom: own, images: []string{sandbox.DefaultImage}, want: sandbox.DefaultImage, legacy: true, managed: true},
		{name: "docker fails", ws: "alpha", down: true, want: own, managed: true, err: "Cannot connect"},
	} {
		f := &imageDocker{images: map[string]string{}, down: c.down}
		for _, i := range c.images {
			f.images[i] = "sha256:" + i
		}
		a := &App{Docker: f.run, Sandbox: &sandbox.Config{Image: sandbox.DefaultImage}}
		if c.custom != "" {
			a.Sandbox.Image = c.custom
		}
		if c.ws != "" {
			a.Workspace = &workspace.Applied{Workspace: &workspace.Workspace{Name: c.ws, Dir: filepath.Join(root, c.ws)}}
		}
		tag, legacy, err := a.WorkspaceImage(ctx)
		if tag != c.want || legacy != c.legacy || a.ManagedImage() != c.managed || (err == nil) != (c.err == "") || (err != nil && !strings.Contains(err.Error(), c.err)) {
			t.Errorf("%s: %q legacy %v managed %v %v, want %q %v %v %q", c.name, tag, legacy, a.ManagedImage(), err, c.want, c.legacy, c.managed, c.err)
		}
		if wantBuild := map[bool]string{true: own, false: c.want}[c.managed]; a.BuildTag() != wantBuild {
			t.Errorf("%s: BuildTag %q, want %q", c.name, a.BuildTag(), wantBuild)
		}
	}
	t.Setenv("ATL_SANDBOX_IMAGE", "mine:1")
	if a := (&App{}); a.CustomImage() != "mine:1" || a.BuildTag() != "mine:1" {
		t.Errorf("sandbox off, $ATL_SANDBOX_IMAGE: %q", a.CustomImage())
	}
}

// TestWorkspaceImageSocketGone: a docker CLI that says "no such file or
// directory" for the daemon's missing socket is docker failing, not the
// image missing: an error, never the own image as if it were not built.
func TestWorkspaceImageSocketGone(t *testing.T) {
	t.Setenv("ATL_SANDBOX_IMAGE", "")
	run := func(_ context.Context, args ...string) (string, error) {
		return "", errors.New("docker " + args[0] + ": failed to connect to the docker API at unix:///var/run/docker.sock; " +
			"check if the path is correct and if the daemon is running: dial unix /var/run/docker.sock: connect: no such file or directory")
	}
	a := &App{Docker: run, Sandbox: &sandbox.Config{Image: sandbox.DefaultImage}}
	a.Workspace = &workspace.Applied{Workspace: &workspace.Workspace{Name: "alpha", Dir: filepath.Join(wsRoot(t), "alpha")}}
	if tag, legacy, err := a.WorkspaceImage(context.Background()); err == nil || legacy || tag != sandbox.DefaultImage+"-alpha" {
		t.Errorf("WorkspaceImage = %q, %v, %v; want the own image and an error", tag, legacy, err)
	}
}

// TestPlannedHarnessesDockerError: when docker cannot say whether the
// workspace still runs on the shared image, nothing is migrated: an
// error, the tables untouched.
func TestPlannedHarnessesDockerError(t *testing.T) {
	ctx := context.Background()
	t.Setenv("ATL_SANDBOX_IMAGE", "")
	f := &imageDocker{images: map[string]string{sandbox.DefaultImage: "sha256:shared"}, probe: "claude\nagy\n", down: true}
	a := wsApp(t, "alpha", "", f)
	if _, err := a.MigrateHarnesses(ctx); err == nil || !strings.Contains(err.Error(), "nothing changed") {
		t.Errorf("migrate: %v", err)
	}
	if err := a.BuildImage(ctx, image.Options{Harnesses: []harness.Name{harness.Claude}}); err == nil {
		t.Error("built")
	}
	if data, _ := os.ReadFile(filepath.Join(a.Workspace.Dir, workspace.File)); len(data) != 0 {
		t.Errorf("atelier.toml written: %q", data)
	}
}

// buildApp is a with a DockerStream that records docker build's arguments
// and puts the image built on f.
func buildApp(a *App, f *imageDocker, streamed *[][]string) {
	a.ImageUser = func() (image.User, error) { return image.User{Name: "ana", UID: 1001, GID: 1002}, nil }
	a.DockerStream = func(_ context.Context, _ io.Reader, _ io.Writer, args ...string) error {
		*streamed = append(*streamed, args)
		if args[0] == "build" {
			f.images[args[2]] = "sha256:new"
			if f.labels == nil {
				f.labels = map[string]string{}
			}
			f.labels[args[2]] = "1" // atl's, as task.Dockerfile labels it
		}
		return nil
	}
}

// TestBuildImageMigrates: the first build of a workspace's own image
// (legacy: the shared one is there) enables what the shared image has,
// added to the tables there (the rest of atelier.toml kept), builds the
// own image with the workspace label, and then cleans up its old images;
// BuildImageAsEnabled builds exactly the tables; none enabled is refused.
func TestBuildImageMigrates(t *testing.T) {
	ctx := context.Background()
	t.Setenv("ATL_SANDBOX_IMAGE", "")
	old := image.BaseRef
	t.Cleanup(func() { image.BaseRef = old })
	image.BaseRef = ""
	setupImages.Clear()
	f := &imageDocker{images: map[string]string{sandbox.DefaultImage: "sha256:shared", image.LocalBase: "sha256:base"}, probe: "claude\n"}
	const toml = "# mine\nrepos = \"r\" # here\n\n[learn]\n"
	a := wsApp(t, "alpha", toml, f)
	var out bytes.Buffer
	a.Out = &out
	var streamed [][]string
	buildApp(a, f, &streamed)
	enabled, migrate, err := a.PlannedHarnesses(ctx)
	if err != nil || enabled != nil || !slices.Equal(migrate, []harness.Name{harness.Claude}) {
		t.Fatalf("planned %v %v %v", enabled, migrate, err)
	}
	if err := a.BuildImage(ctx, image.Options{}); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(filepath.Join(a.Workspace.Dir, workspace.File))
	if string(data) != toml+"\n[harnesses.claude]\n" {
		t.Errorf("atelier.toml:\n%s", data)
	}
	if !strings.Contains(out.String(), "enabled Claude Code (claude): [harnesses.claude] in atelier.toml (the shared image atelier-task") {
		t.Errorf("output: %s", out.String())
	}
	got := strings.Join(streamed[len(streamed)-1], " ")
	for _, w := range []string{"build -t atelier-task-alpha ", "INSTALL_CLAUDE=1 --build-arg INSTALL_ANTIGRAVITY=0 ", "--build-arg WORKSPACE=alpha -"} {
		if !strings.Contains(got, w) {
			t.Errorf("docker %s lacks %q", got, w)
		}
	}
	if !slices.ContainsFunc(f.calls, func(c []string) bool { return strings.Join(c[:2], " ") == "image ls" }) {
		t.Errorf("no clean-up after the build: %q", f.calls)
	}
	if _, legacy, _ := a.WorkspaceImage(ctx); legacy {
		t.Error("still legacy after the build")
	}

	// The tables say what is built; none is refused.
	if _, err := workspace.EnableHarness(a.Workspace.Dir, "agy"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := workspace.DisableHarness(a.Workspace.Dir, "agy"); err != nil {
		t.Fatal(err)
	}
	if err := a.BuildImageAsEnabled(ctx, image.Options{}); err != nil || !strings.Contains(strings.Join(streamed[len(streamed)-1], " "), "INSTALL_CLAUDE=1 --build-arg INSTALL_ANTIGRAVITY=0 ") {
		t.Errorf("as enabled: %v %q", err, streamed[len(streamed)-1])
	}
	b := wsApp(t, "beta", "", f)
	buildApp(b, f, &streamed)
	if err := b.BuildImageAsEnabled(ctx, image.Options{}); err == nil || !strings.Contains(err.Error(), "enables no harness") {
		t.Errorf("none enabled: %v", err)
	}
	// o.Harnesses are enabled first.
	if err := b.BuildImage(ctx, image.Options{Harnesses: []harness.Name{harness.Claude}}); err != nil {
		t.Fatal(err)
	}
	if en, _ := b.EnabledHarnesses(); !slices.Equal(en, []harness.Name{harness.Claude}) {
		t.Errorf("beta enables %v", en)
	}
}

// cleanDocker fakes the docker calls of CleanImages. With byID set,
// inspect answers per container like docker: byID's image of each, and if
// any is not in byID, only a "No such container" error.
type cleanDocker struct {
	dangling, containers, inUse string
	byID                        map[string]string
	calls                       [][]string
}

func (f *cleanDocker) run(_ context.Context, args ...string) (string, error) {
	f.calls = append(f.calls, args)
	switch {
	case args[0] == "image" && args[1] == "ls":
		return f.dangling, nil
	case args[0] == "ps":
		return f.containers, nil
	case args[0] == "inspect" && f.byID != nil:
		var out []string
		for _, id := range args[slices.Index(args, "{{.Image}}")+1:] {
			img, ok := f.byID[id]
			if !ok {
				return "", errors.New("docker inspect: Error response from daemon: No such container: " + id)
			}
			out = append(out, img)
		}
		return strings.Join(out, "\n"), nil
	case args[0] == "inspect":
		return f.inUse, nil
	case args[0] == "image" && args[1] == "rm":
		return "Deleted", nil
	}
	return "", nil
}

// TestCleanImages: only the workspace's dangling images with atl's
// labels, and of those only the ones no container uses, are removed
// (without -f); nothing for a workspace without its own image.
func TestCleanImages(t *testing.T) {
	ctx := context.Background()
	t.Setenv("ATL_SANDBOX_IMAGE", "")
	f := &cleanDocker{dangling: "sha256:old\nsha256:used\nsha256:old", containers: "c1\nc2", inUse: "sha256:used\nsha256:cur"}
	a := wsApp(t, "alpha", "", &imageDocker{})
	a.Docker = f.run
	a.CleanImages(ctx)
	ls := strings.Join(f.calls[0], " ")
	for _, w := range []string{"--filter dangling=true", "--filter label=" + image.TaskLayerLabel + "=1", "--filter label=" + image.WorkspaceLabel + "=alpha"} {
		if !strings.Contains(ls, w) {
			t.Errorf("docker %s lacks %q", ls, w)
		}
	}
	var removed []string
	for _, c := range f.calls {
		if c[0] == "image" && c[1] == "rm" {
			removed = append(removed, strings.Join(c[2:], " "))
		}
	}
	if !slices.Equal(removed, []string{"sha256:old"}) {
		t.Errorf("removed %q, want only sha256:old", removed)
	}

	// No workspace, or a custom image: no docker call at all.
	for _, b := range []*App{{Docker: f.run}, {Docker: f.run, Sandbox: &sandbox.Config{Image: "corp/dev"}, Workspace: a.Workspace}} {
		f.calls = nil
		b.CleanImages(ctx)
		if len(f.calls) != 0 {
			t.Errorf("not the workspace's own image: %q", f.calls)
		}
	}
	// Containers that cannot be told: nothing removed.
	f = &cleanDocker{dangling: "sha256:old", containers: "c1"}
	a.Docker = f.run
	a.CleanImages(ctx)
	if slices.ContainsFunc(f.calls, func(c []string) bool { return c[0] == "image" && c[1] == "rm" }) {
		t.Errorf("removed without knowing what containers use: %q", f.calls)
	}

	// A container removed between docker ps and docker inspect uses no
	// image: the others' are still told, without a warning. If all are
	// gone, none is in use.
	rmCalls := func(calls [][]string) []string {
		var rm []string
		for _, c := range calls {
			if c[0] == "image" && c[1] == "rm" {
				rm = append(rm, strings.Join(c[2:], " "))
			}
		}
		return rm
	}
	for _, c := range []struct {
		byID map[string]string
		want []string
	}{
		{map[string]string{"c1": "sha256:used"}, []string{"sha256:old"}},
		{map[string]string{}, []string{"sha256:old", "sha256:used"}},
	} {
		f = &cleanDocker{dangling: "sha256:old\nsha256:used", containers: "c1\nc2", byID: c.byID}
		var out strings.Builder
		a.Docker, a.Out = f.run, &out
		a.CleanImages(ctx)
		if got := rmCalls(f.calls); !slices.Equal(got, c.want) {
			t.Errorf("containers %v: removed %q, want %q", c.byID, got, c.want)
		}
		if out.Len() != 0 {
			t.Errorf("containers %v: output %q", c.byID, out.String())
		}
	}
	// Another failure while asking for each alone: nothing removed.
	f = &cleanDocker{dangling: "sha256:old", containers: "c1\nc2", byID: map[string]string{"c1": "sha256:used"}}
	a.Docker = func(ctx context.Context, args ...string) (string, error) {
		if args[0] == "inspect" && slices.Equal(args[len(args)-2:], []string{"{{.Image}}", "c1"}) {
			return "", errors.New("docker inspect: Error response from daemon: permission denied")
		}
		return f.run(ctx, args...)
	}
	a.Out = io.Discard
	a.CleanImages(ctx)
	if got := rmCalls(f.calls); len(got) != 0 {
		t.Errorf("removed %q although a container could not be told", got)
	}
}

func TestUnusedImages(t *testing.T) {
	for _, c := range []struct {
		cands []string
		used  map[string]bool
		want  []string
	}{
		{nil, nil, nil},
		{[]string{"a", "b", "a"}, map[string]bool{}, []string{"a", "b"}},
		{[]string{"a", "b"}, map[string]bool{"a": true, "b": true}, nil},
		{[]string{"a", "b", "c"}, map[string]bool{"b": true}, []string{"a", "c"}},
	} {
		if got := unusedImages(c.cands, c.used); !slices.Equal(got, c.want) {
			t.Errorf("unusedImages(%v, %v) = %v, want %v", c.cands, c.used, got, c.want)
		}
	}
}

// TestBuildImageChosenTables: tables are the user's choice: a workspace
// with tables (atl workspace new wrote them) that still runs on the shared
// image builds only those on its first build; one without any table would
// move what the shared image has.
func TestBuildImageChosenTables(t *testing.T) {
	ctx := context.Background()
	t.Setenv("ATL_SANDBOX_IMAGE", "")
	old := image.BaseRef
	t.Cleanup(func() { image.BaseRef = old })
	image.BaseRef = ""
	setupImages.Clear()
	f := &imageDocker{images: map[string]string{sandbox.DefaultImage: "sha256:both", image.LocalBase: "sha256:base"}, probe: "claude\nagy\n"}
	bare := wsApp(t, "bare", "", f)
	if _, migrate, err := bare.PlannedHarnesses(ctx); err != nil || !slices.Equal(migrate, []harness.Name{harness.Claude, harness.Antigravity}) {
		t.Errorf("no tables: migrate %v, %v", migrate, err)
	}
	const toml = "[harnesses.claude]\n"
	a := wsApp(t, "chosen", toml, f)
	var streamed [][]string
	buildApp(a, f, &streamed)
	if _, legacy, _ := a.WorkspaceImage(ctx); !legacy {
		t.Fatal("not legacy before the first build")
	}
	if enabled, migrate, err := a.PlannedHarnesses(ctx); err != nil || migrate != nil || !slices.Equal(enabled, []harness.Name{harness.Claude}) {
		t.Errorf("tables: %v %v %v", enabled, migrate, err)
	}
	if err := a.BuildImage(ctx, image.Options{}); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(streamed[len(streamed)-1], " "); !strings.Contains(got, "-t atelier-task-chosen ") || !strings.Contains(got, "INSTALL_CLAUDE=1 --build-arg INSTALL_ANTIGRAVITY=0 ") {
		t.Errorf("docker %s", got)
	}
	if data, _ := os.ReadFile(filepath.Join(a.Workspace.Dir, workspace.File)); string(data) != toml {
		t.Errorf("atelier.toml: %q", data)
	}
}

// TestEnsureContainerDockerError: when docker cannot say which image the
// workspace runs on, a session start fails before touching the task's
// container: guessing the own image would change its spec and replace
// an idle container with one of an image that may not exist.
func TestEnsureContainerDockerError(t *testing.T) {
	e, fd := sandboxEnv(t)
	ctx := context.Background()
	t.Setenv("ATL_SANDBOX_IMAGE", "")
	task := e.task(t, "boxed", model.StatusActive, true)
	e.app.Sandbox = &sandbox.Config{Image: sandbox.DefaultImage}
	e.app.Workspace = &workspace.Applied{Workspace: &workspace.Workspace{Name: "alpha", Dir: filepath.Join(wsRoot(t), "alpha")}}
	fd.label = "idle" // a container exists
	fd.imageErr = errors.New("docker image: Error response from daemon: permission denied")
	if _, err := e.app.ensureContainer(ctx, task, e.app.newLaunchImage(task)); err == nil || !strings.Contains(err.Error(), "permission denied") {
		t.Fatalf("ensureContainer: %v", err)
	}
	for _, c := range fd.calls {
		if c[0] == "rm" || c[0] == "run" {
			t.Errorf("docker %v", c)
		}
	}
}
