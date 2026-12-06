package app

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/andreujuanc/atelier/internal/harness"
	"github.com/andreujuanc/atelier/internal/image"
	"github.com/andreujuanc/atelier/internal/sandbox"
	"github.com/andreujuanc/atelier/internal/workspace"
)

// ImageStatus is what `atl image status` says of the workspace's task
// image (WorkspaceImage). The fields are a stable contract (also as JSON).
type ImageStatus struct {
	// Tag is the image's name (WorkspaceImage): the workspace's [sandbox]
	// image ($ATL_SANDBOX_IMAGE), else its own atelier-task-<workspace>
	// (the shared sandbox.DefaultImage while Legacy, and without a
	// workspace). A project's image is not considered.
	Tag string `json:"tag"`
	// Legacy: the workspace has no own image yet and runs on the shared
	// one (Tag); its first atl image build moves it to Own.
	Legacy bool `json:"legacy,omitempty"`
	// Own is the workspace's own image when Legacy.
	Own string `json:"own,omitempty"`
	// Enabled are the harnesses the workspace's [harnesses.*] tables
	// enable (its own image only), in harness.All's order.
	Enabled []harness.Name `json:"enabled,omitempty"`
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

// ImageStatus reports on the workspace's task image (WorkspaceImage):
// whether it is on the Docker daemon, its ID, the harnesses in it (a probe
// container of it; its agy answer is remembered for imageHasAgy) and the
// base image `atl image build` would use. What it cannot find out is in
// Err; the error is only ctx's.
func (a *App) ImageStatus(ctx context.Context) (ImageStatus, error) {
	st := ImageStatus{Tag: a.BuildTag(), Harnesses: []harness.Name{}}
	if a.ManagedImage() {
		enabled, err := a.EnabledHarnesses()
		if err != nil {
			st.Err = cleanLine(err.Error())
		}
		st.Enabled = enabled
	}
	if _, err := a.checkDocker(ctx); err != nil {
		st.Err = err.Error()
		st.BaseRef = image.BaseRef
		return st, ctx.Err()
	}
	var err error
	if st.Tag, st.Legacy, err = a.WorkspaceImage(ctx); err != nil {
		st.Err = err.Error()
		return st, ctx.Err()
	}
	if st.Legacy {
		st.Own = a.OwnImage()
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

// DefaultImageAgents is what `atl image build` installs in an image whose
// harnesses no [harnesses.*] says (a custom one, the shared one without a
// workspace, a workspace's first build with none) when not told which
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

// BuildImage builds the workspace's task image (BuildTag) with
// image.Builder: o's Tag and User default to it and the user running atl
// (ImageUser). The workspace's own image (ManagedImage) gets the
// harnesses its [harnesses.*] tables enable, o.Harnesses enabled there
// first (enableForBuild: on a first build with no table, those of the
// shared image it moves from too); none at all is an error. After building it, the
// workspace's old images no container uses are removed (CleanImages).
func (a *App) BuildImage(ctx context.Context, o image.Options) error {
	return a.buildImage(ctx, o, true)
}

// BuildImageAsEnabled is BuildImage of exactly what [harnesses.*] enables
// (o.Harnesses added), without the move's migration: for atl harness rm,
// which migrates first (MigrateHarnesses) and then removes a table the
// migration must not bring back.
func (a *App) BuildImageAsEnabled(ctx context.Context, o image.Options) error {
	return a.buildImage(ctx, o, false)
}

func (a *App) buildImage(ctx context.Context, o image.Options, migrate bool) error {
	if o.Tag == "" {
		o.Tag = a.BuildTag()
	}
	managed := a.ManagedImage() && o.Tag == a.OwnImage()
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
	if managed {
		hs, err := a.enableForBuild(ctx, o.Harnesses, migrate)
		if err != nil {
			return err
		}
		if len(hs) == 0 {
			return fmt.Errorf("workspace %s enables no harness ([harnesses.<name>] in %s): enable one with %s harness add <name>",
				a.appliedWorkspace(), workspace.File, a.AtlCommand())
		}
		o.Harnesses, o.Workspace = hs, a.imageSuffix()
	}
	b := &image.Builder{Docker: a.docker(), Stream: a.DockerStream, Out: a.Out}
	if a.Now != nil {
		b.Now = a.Now
	}
	if err := b.Build(ctx, o); err != nil {
		return err
	}
	if managed {
		a.CleanImages(ctx)
	}
	return nil
}

// EnabledHarnesses are the harnesses the workspace's [harnesses.*] tables
// enable (workspace.Config.Enabled), read from its atelier.toml now; nil
// without a workspace.
func (a *App) EnabledHarnesses() ([]harness.Name, error) {
	if a.appliedWorkspace() == "" {
		return nil, nil
	}
	c, err := workspace.ReadConfig(a.Workspace.Dir)
	if err != nil {
		return nil, err
	}
	return c.Enabled(), nil
}

// PlannedHarnesses is what a build of the workspace's own image would
// install: enabled, the harnesses [harnesses.*] enables, and migrate,
// those the shared image has, while the workspace still runs on that image
// (legacy) and has no table at all: its first build keeps them. Tables
// are the user's choice (atl workspace new writes them): never extended.
func (a *App) PlannedHarnesses(ctx context.Context) (enabled, migrate []harness.Name, err error) {
	if enabled, err = a.EnabledHarnesses(); err != nil {
		return nil, nil, err
	}
	_, legacy, err := a.WorkspaceImage(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("cannot tell whether workspace %s still runs on the shared image (nothing changed): %w", a.appliedWorkspace(), err)
	}
	if legacy && len(enabled) == 0 {
		info, err := imageInfo(ctx, a.docker(), sandbox.DefaultImage)
		if err != nil {
			return nil, nil, fmt.Errorf("the harnesses of the shared image %s: %w", sandbox.DefaultImage, err)
		}
		migrate = info.Agents
	}
	return enabled, migrate, nil
}

// MigrateHarnesses enables, while the workspace still runs on the shared
// image (legacy) without any table, the harnesses that image has
// (PlannedHarnesses), as its first build would, saying so on Out; it
// returns every harness enabled then. Whatever writes a table in legacy
// mode (atl harness add, rm) migrates first: its own table would stop the
// migration, dropping the shared image's other harnesses (atl harness rm
// after its checks: nothing is written when one refuses). The
// workspace's own image only (CheckManagedImage).
func (a *App) MigrateHarnesses(ctx context.Context) ([]harness.Name, error) {
	if err := a.CheckManagedImage(); err != nil {
		return nil, err
	}
	return a.enableForBuild(ctx, nil, true)
}

// enableForBuild enables, before a build of the workspace's own image, the
// harnesses add and, withMigrate on a first build with no table, those of
// the shared image it moves from (PlannedHarnesses, decided before add is
// written: atl image build --agents migrates first too), saying so on Out; it returns
// every harness enabled then.
func (a *App) enableForBuild(ctx context.Context, add []harness.Name, withMigrate bool) ([]harness.Name, error) {
	var migrate []harness.Name
	if withMigrate {
		var err error
		if _, migrate, err = a.PlannedHarnesses(ctx); err != nil {
			return nil, err
		}
	}
	for _, n := range UnionAgents(add, migrate) {
		added, err := workspace.EnableHarness(a.Workspace.Dir, string(n))
		if err != nil {
			return nil, err
		}
		if added {
			why := ""
			if slices.Contains(migrate, n) {
				why = " (the shared image " + sandbox.DefaultImage + " this workspace moves from has it)"
			}
			fmt.Fprintf(a.out(), "==> enabled %s: [harnesses.%s] in %s%s\n", harness.Label(n), n, workspace.File, why)
		}
	}
	return a.EnabledHarnesses()
}
