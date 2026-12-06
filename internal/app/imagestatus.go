package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/andreujuanc/atelier/internal/harness"
	"github.com/andreujuanc/atelier/internal/image"
	"github.com/andreujuanc/atelier/internal/sandbox"
)

// ImageStatus is what `atl image status` says of the workspace's task
// image (WorkspaceImage). The fields are a stable contract (also as JSON).
type ImageStatus struct {
	// Tag is the image's name: the workspace's [sandbox] image
	// ($ATL_SANDBOX_IMAGE), else sandbox.DefaultImage. A project's image
	// is not considered.
	Tag string `json:"tag"`
	// Present: the image is on the Docker daemon.
	Present bool `json:"present"`
	// ID is its image ID, if present.
	ID string `json:"id,omitempty"`
	// AtlBuilt: the image is atl's (`atl image build`: it
	// has image.TaskLayerLabel), so `atl image build` may rebuild it. False
	// for a custom image, and for one an older build-images built before the label:
	// `atl image build` refuses to replace such an image without --force,
	// unless it is sandbox.DefaultImage.
	AtlBuilt bool `json:"atl_built"`
	// Harnesses are the agent CLIs found on a session's PATH in it, in
	// harness.All's order (empty when not present or not asked).
	Harnesses []harness.Name `json:"harnesses"`
	// BaseRef is the base image `atl image build` would build on without
	// --base: the release's (by digest), else image.LocalBase if it is on
	// the daemon; "" when there is none.
	BaseRef string `json:"base_ref"`
	// Err says what could not be found out (Docker unreachable, the probe
	// failed); "" if nothing.
	Err string `json:"error,omitempty"`
}

// imageHarnessProbe is $0 of the script that lists the harness binaries
// of an image (imageHarnessProbeArgs).
const imageHarnessProbe = "atl-image-harnesses"

// imageHarnessProbeArgs is the docker command (for App.Docker) that
// prints, one per line, which harness binaries are on a session's PATH in
// image (an image ID): harnessProbeArgs's script in a throwaway container
// of the image, never pulled, with no network, with agyImageProbeArgs's
// PATH: the project's (path, if not "") or the image's. The binaries are
// the script's arguments.
func imageHarnessProbeArgs(image, path string) []string {
	args := []string{"run", "--rm", "--pull=never", "--network=none"}
	if path != "" {
		args = append(args, "-e", "PATH="+path)
	}
	args = append(args, "--entrypoint", "sh", image, "-c",
		`PATH=`+filepath.Dir(sandbox.InBin)+`:$PATH; for b; do command -v "$b" >/dev/null 2>&1 && printf '%s\n' "$b"; done; exit 0`,
		imageHarnessProbe)
	for _, h := range harness.All() {
		args = append(args, h.Binary())
	}
	return args
}

// WorkspaceImage is the workspace's task image, the one `atl image build`
// builds: the sandbox setting's ([sandbox] image, $ATL_SANDBOX_IMAGE),
// else sandbox.DefaultImage. taskImage resolves it the same way for a task
// whose project has no image.
func (a *App) WorkspaceImage() string {
	if a.Sandbox != nil && a.Sandbox.Image != "" {
		return a.Sandbox.Image
	}
	if v := strings.TrimSpace(os.Getenv("ATL_SANDBOX_IMAGE")); v != "" {
		return v
	}
	return sandbox.DefaultImage
}

// ImageStatus reports on the workspace's task image (WorkspaceImage):
// whether it is on the Docker daemon, its ID, the harnesses in it (a probe
// container of it; its agy answer is remembered for imageHasAgy) and the
// base image `atl image build` would use. What it cannot find out is in
// Err; the error is only ctx's.
func (a *App) ImageStatus(ctx context.Context) (ImageStatus, error) {
	st := ImageStatus{Tag: a.WorkspaceImage(), Harnesses: []harness.Name{}}
	if _, err := a.checkDocker(ctx); err != nil {
		st.Err = err.Error()
		st.BaseRef = image.BaseRef
		return st, ctx.Err()
	}
	if base, err := image.ResolveBase(ctx, a.docker(), ""); err == nil {
		st.BaseRef = base.Ref
	} else if !errors.As(err, new(image.NoBaseError)) {
		st.Err = "base image: " + cleanLine(err.Error())
	}
	id, err := a.imageID(ctx, st.Tag)
	if sandbox.IsNoSuch(err) {
		return st, ctx.Err()
	}
	if err != nil {
		st.Err = cleanLine(err.Error())
		return st, ctx.Err()
	}
	st.Present, st.ID = true, id
	_, built, err := image.TaskLayerBuilt(ctx, a.docker(), id)
	if err != nil {
		st.Err = "ask the image for its labels: " + cleanLine(err.Error())
		return st, ctx.Err()
	}
	st.AtlBuilt = built
	pctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	out, err := a.docker()(pctx, imageHarnessProbeArgs(id, "")...)
	if err != nil {
		st.Err = "ask the image for its agent CLIs: " + cleanLine(err.Error())
		return st, ctx.Err()
	}
	st.Harnesses = parseHarnessProbe(out)
	hasAgy := slices.Contains(st.Harnesses, harness.Antigravity)
	answers := map[string]bool{agyImageKey(id, ""): hasAgy}
	if !strings.ContainsAny(st.Tag, " \t\n|") {
		answers[agyImageKey("ref:"+st.Tag, "")] = hasAgy
	}
	a.rememberAgyImage(answers)
	return st, ctx.Err()
}

// DefaultImageAgents is what `atl image build` installs when not told which
// agent CLIs (its default, the question's preselection): those st's image
// has, plus the workspace's preferred harness (atelier.toml's harness,
// $ATL_HARNESS); Claude Code when that is none. A rebuild never drops an
// agent CLI by itself.
func (a *App) DefaultImageAgents(st ImageStatus) []harness.Name {
	want := map[harness.Name]bool{}
	if st.Present {
		for _, n := range st.Harnesses {
			want[n] = true
		}
	}
	if p, _ := a.preferredHarness(); p != "" {
		if h, err := harness.Get(p); err == nil {
			want[h.Name()] = true
		}
	}
	var out []harness.Name
	for _, h := range harness.All() {
		if want[h.Name()] {
			out = append(out, h.Name())
		}
	}
	if len(out) == 0 {
		out = []harness.Name{harness.Claude}
	}
	return out
}

// BuildImage builds the workspace's task image (WorkspaceImage) with
// image.Builder: o's Tag and User default to it and the user running atl
// (ImageUser).
func (a *App) BuildImage(ctx context.Context, o image.Options) error {
	if o.Tag == "" {
		o.Tag = a.WorkspaceImage()
	}
	if o.User.Name == "" {
		current := a.ImageUser
		if current == nil {
			current = image.CurrentUser
		}
		u, err := current()
		if err != nil {
			return err
		}
		o.User = u
	}
	if _, err := a.checkDocker(ctx); err != nil {
		return err
	}
	b := &image.Builder{Docker: a.docker(), Stream: a.DockerStream, Out: a.Out}
	if a.Now != nil {
		b.Now = a.Now
	}
	return b.Build(ctx, o)
}
