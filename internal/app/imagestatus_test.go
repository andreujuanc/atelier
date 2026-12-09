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
	"testing"

	"github.com/andreujuanc/atelier/internal/harness"
	"github.com/andreujuanc/atelier/internal/image"
	"github.com/andreujuanc/atelier/internal/sandbox"
)

// imageDocker fakes the docker calls of ImageStatus and BuildImage:
// images on the daemon (name → ID) and their image.TaskLayerLabel, the
// probe's output, the daemon down.
type imageDocker struct {
	images map[string]string
	labels map[string]string
	probe  string
	down   bool
	calls  [][]string
}

func (f *imageDocker) run(_ context.Context, args ...string) (string, error) {
	f.calls = append(f.calls, args)
	if f.down {
		return "", errors.New("docker " + args[0] + ": Cannot connect to the Docker daemon")
	}
	switch {
	case args[0] == "version":
		return "29.0", nil
	case args[0] == "image" && args[1] == "inspect":
		ref := args[len(args)-1]
		id, ok := f.images[ref]
		if !ok {
			for _, v := range f.images {
				ok = ok || v == ref
			}
			id = ref
		}
		if !ok {
			return "", errors.New("docker image: Error: No such image: " + ref)
		}
		if strings.Contains(args[3], image.TaskLayerLabel) {
			return f.labels[ref], nil
		}
		return id, nil
	case args[0] == "run":
		return f.probe, nil
	}
	return "", errors.New("unexpected docker " + strings.Join(args, " "))
}

// TestImageStatus: the image's presence, ID, harnesses (a probe of the
// image by ID, never pulled, no network, both binaries as arguments) and
// the base atl would build on; the agy answer is remembered for
// imageHasAgy; Docker down is Err.
func TestImageStatus(t *testing.T) {
	ctx := context.Background()
	t.Setenv("ATL_SANDBOX_IMAGE", "")
	old := image.BaseRef
	t.Cleanup(func() { image.BaseRef = old })
	image.BaseRef = ""
	const id = "sha256:1111111111111111111111111111111111111111111111111111111111111111"

	state := t.TempDir()
	f := &imageDocker{images: map[string]string{sandbox.DefaultImage: id, image.LocalBase: "sha256:2"}, labels: map[string]string{id: "1"}, probe: "claude\nagy\n"}
	a := &App{Docker: f.run}
	a.Paths.StateDir = state
	st, err := a.ImageStatus(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want := ImageStatus{Tag: sandbox.DefaultImage, Present: true, ID: id, AtlBuilt: true, Harnesses: []harness.Name{harness.Claude, harness.Antigravity}, BaseRef: image.LocalBase}
	if st.Tag != want.Tag || st.Present != want.Present || st.ID != want.ID || st.AtlBuilt != want.AtlBuilt || !slices.Equal(st.Harnesses, want.Harnesses) || st.BaseRef != want.BaseRef || st.Err != "" {
		t.Errorf("got %+v, want %+v", st, want)
	}
	probe := f.calls[len(f.calls)-1]
	if got := strings.Join(probe[:8], " "); got != "run --rm --pull=never --network=none --entrypoint sh "+id+" -c" ||
		!slices.Equal(probe[len(probe)-3:], []string{imageHarnessProbe, "claude", "agy"}) ||
		!strings.Contains(probe[8], "PATH="+filepath.Dir(sandbox.InBin)+":$PATH") {
		t.Errorf("probe %q", probe)
	}
	// imageHasAgy asks no more.
	n := len(f.calls)
	if has, err := (&App{Docker: f.run, Paths: a.Paths}).imageHasAgy(ctx, sandbox.DefaultImage, ""); err != nil || !has || len(f.calls) != n+1 {
		t.Errorf("imageHasAgy after ImageStatus: %v, %v, %d more docker calls (want only the inspect)", has, err, len(f.calls)-n)
	}
	if data, _ := os.ReadFile(filepath.Join(state, agyImagesFile)); !strings.Contains(string(data), id+" 1") || !strings.Contains(string(data), "ref:atelier-task 1") {
		t.Errorf("%s: %q", agyImagesFile, data)
	}

	// Claude Code only; a release's base; no label (a custom image).
	image.BaseRef = image.Repository + "@sha256:abc"
	f.probe = "claude\n"
	f.labels = nil
	st, _ = (&App{Docker: f.run}).ImageStatus(ctx)
	if !slices.Equal(st.Harnesses, []harness.Name{harness.Claude}) || st.BaseRef != image.BaseRef || st.AtlBuilt {
		t.Errorf("claude only: %+v", st)
	}

	// Missing image; no base in a dev build.
	image.BaseRef = ""
	f = &imageDocker{images: map[string]string{}}
	st, err = (&App{Docker: f.run}).ImageStatus(ctx)
	if err != nil || st.Present || st.ID != "" || len(st.Harnesses) != 0 || st.Harnesses == nil || st.BaseRef != "" || st.Err != "" {
		t.Errorf("missing: %+v, %v", st, err)
	}
	if slices.ContainsFunc(f.calls, func(c []string) bool { return c[0] == "run" || c[0] == "pull" }) {
		t.Errorf("probed or pulled a missing image: %q", f.calls)
	}

	// Docker down.
	st, err = (&App{Docker: (&imageDocker{down: true}).run}).ImageStatus(ctx)
	if err != nil || st.Present || !strings.Contains(st.Err, "cannot reach Docker") {
		t.Errorf("docker down: %+v, %v", st, err)
	}
}

// TestBuildImage: BuildImage builds the workspace's image for the user
// running atl (ImageUser), streaming docker build of the task layer.
func TestBuildImage(t *testing.T) {
	ctx := context.Background()
	t.Setenv("ATL_SANDBOX_IMAGE", "ws-task")
	old := image.BaseRef
	t.Cleanup(func() { image.BaseRef = old })
	image.BaseRef = ""
	f := &imageDocker{images: map[string]string{image.LocalBase: "sha256:2"}}
	var streamed [][]string
	var stdin string
	var out bytes.Buffer
	a := &App{Docker: f.run, Out: &out, DockerStream: func(_ context.Context, in io.Reader, w io.Writer, args ...string) error {
		streamed = append(streamed, args)
		if in != nil {
			b, _ := io.ReadAll(in)
			stdin = string(b)
		}
		if args[0] == "build" {
			f.images[args[2]] = "sha256:3"
		}
		return nil
	}}
	a.ImageUser = func() (image.User, error) { return image.User{Name: "ana", UID: 1001, GID: 1002}, nil }
	if err := a.BuildImage(ctx, image.Options{Harnesses: []harness.Name{harness.Claude}}); err != nil {
		t.Fatal(err)
	}
	if len(streamed) != 1 || stdin != image.TaskDockerfile {
		t.Fatalf("streamed %q", streamed)
	}
	got := strings.Join(streamed[0], " ")
	for _, w := range []string{"build -t ws-task ", "BASE=" + image.LocalBase + " ", "USERNAME=ana --build-arg UID=1001 --build-arg GID=1002 ", "INSTALL_CLAUDE=1 "} {
		if !strings.Contains(got, w) {
			t.Errorf("docker %s lacks %q", got, w)
		}
	}
	a.ImageUser = func() (image.User, error) { return image.User{Name: "root"}, nil }
	if err := a.BuildImage(ctx, image.Options{}); err == nil || !strings.Contains(err.Error(), "regular user") {
		t.Errorf("root: %v", err)
	}
	if err := (&App{Docker: (&imageDocker{down: true}).run}).BuildImage(ctx, image.Options{User: image.User{Name: "ana", UID: 1001}}); err == nil || !strings.Contains(err.Error(), "cannot reach Docker") {
		t.Errorf("docker down: %v", err)
	}
}

// TestDefaultImageAgents: what the image has plus the workspace's
// harness; Claude Code when that is nothing.
func TestDefaultImageAgents(t *testing.T) {
	both := []harness.Name{harness.Claude, harness.Antigravity}
	for _, c := range []struct {
		pref string
		st   ImageStatus
		want []harness.Name
	}{
		{"", ImageStatus{}, []harness.Name{harness.Claude}},
		{"agy", ImageStatus{}, []harness.Name{harness.Antigravity}},
		{"", ImageStatus{Present: true, Harnesses: []harness.Name{harness.Antigravity}}, []harness.Name{harness.Antigravity}},
		{"claude", ImageStatus{Present: true, Harnesses: []harness.Name{harness.Antigravity}}, both},
		{"antigravity", ImageStatus{Present: true, Harnesses: []harness.Name{harness.Claude}}, both},
		{"", ImageStatus{Present: true, Harnesses: both}, both},
		{"codex", ImageStatus{Present: true, Harnesses: []harness.Name{}}, []harness.Name{harness.Claude}},
	} {
		t.Setenv(harness.EnvVar, c.pref)
		if got := (&App{}).DefaultImageAgents(c.st); !slices.Equal(got, c.want) {
			t.Errorf("%q, %+v: %v, want %v", c.pref, c.st, got, c.want)
		}
	}
}

// TestMissingImageNamesImageBuild: the missing-image lines name atl image
// build (not build-images, which builds only the base), but not for a
// project's image.
func TestMissingImageNamesImageBuild(t *testing.T) {
	if d := missingImageDetail(sandbox.DefaultImage, "default"); !strings.Contains(d, "build it with: atl image build") || strings.Contains(d, "build-images") {
		t.Errorf("default: %s", d)
	}
	if d := missingImageDetail("mine:1", "$ATL_SANDBOX_IMAGE"); !strings.Contains(d, "atl image build") {
		t.Errorf("$ATL_SANDBOX_IMAGE: %s", d)
	}
	if d := missingImageDetail("shop:1", "project shop"); strings.Contains(d, "atl image build") {
		t.Errorf("project: %s", d)
	}
}

// TestUnpulledImageMissing: the one line for an image atl does not pull
// says for whom and why; atl's own image gets missingImage's line.
func TestUnpulledImageMissing(t *testing.T) {
	if err := unpulledImageMissing(sandbox.DefaultImage, "(x)"); err.Error() != missingImage(sandbox.DefaultImage, "default").Error() {
		t.Errorf("atl's image: %v", err)
	}
	tail := ": build it with " + sandbox.BuildImage + ", or pull it yourself"
	for err, want := range map[error]string{
		assistantImageMissing("mine:1"):                                "for the assistant (it runs the image's claude)",
		unpulledImageMissing("mine:1", "(its claude makes the token)"): "(its claude makes the token)",
	} {
		if want = "task image mine:1 (from $ATL_SANDBOX_IMAGE) is not on the Docker daemon, and atl does not pull it " + want + tail; err.Error() != want {
			t.Errorf("got  %s\nwant %s", err, want)
		}
	}
}
