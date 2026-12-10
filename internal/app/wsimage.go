package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/andreujuanc/atelier/internal/image"
	"github.com/andreujuanc/atelier/internal/sandbox"
	"github.com/andreujuanc/atelier/internal/workspace"
)

// Each workspace has its own task image, atelier-task-<workspace>
// (workspace.Image), built from its [harnesses.*] tables. A workspace
// whose own image is not built yet runs on the shared sandbox.DefaultImage
// that every workspace used before (legacy) until its first build; atl
// without a workspace keeps using the shared one. A [sandbox] image
// ($ATL_SANDBOX_IMAGE) is the user's to manage. See docs/sandbox.md.

// appliedWorkspace is the name of the workspace atl applied, "" without one
// (atl image with no workspace, atl in a task container).
func (a *App) appliedWorkspace() string {
	if a.Workspace == nil || a.Workspace.Workspace == nil {
		return ""
	}
	return a.Workspace.Name
}

// imageSuffix names the workspace in its own image and that image's
// image.WorkspaceLabel (workspace.ImageSuffix); "" without a workspace.
func (a *App) imageSuffix() string {
	if a.appliedWorkspace() == "" {
		return ""
	}
	return workspace.ImageSuffix(a.Workspace.Name, a.Workspace.Dir)
}

// CustomImage is the workspace's user-managed task image: the [sandbox]
// image setting ($ATL_SANDBOX_IMAGE) when it names another image than
// sandbox.DefaultImage and the workspace's own (OwnImage); "" when there
// is none.
func (a *App) CustomImage() string {
	img := strings.TrimSpace(os.Getenv("ATL_SANDBOX_IMAGE"))
	if a.Sandbox != nil {
		img = a.Sandbox.Image
	}
	if img == sandbox.DefaultImage || img == a.OwnImage() {
		return ""
	}
	return img
}

// OwnImage is the image atl builds for the workspace from its
// [harnesses.*] tables (workspace.Image): atelier-task-<workspace>, the
// shared sandbox.DefaultImage without a workspace.
func (a *App) OwnImage() string {
	if a.appliedWorkspace() == "" {
		return sandbox.DefaultImage
	}
	return workspace.Image(a.Workspace.Name, a.Workspace.Dir)
}

// BuildTag is the image `atl image build` builds: CustomImage, else
// OwnImage.
func (a *App) BuildTag() string {
	if c := a.CustomImage(); c != "" {
		return c
	}
	return a.OwnImage()
}

// ManagedImage reports whether the workspace's task image is its own
// (OwnImage), whose harnesses its [harnesses.*] tables say: a workspace,
// no custom image. atl harness add and rm need one.
func (a *App) ManagedImage() bool {
	return a.CustomImage() == "" && a.OwnImage() != sandbox.DefaultImage
}

// WorkspaceImage returns the image task containers of the workspace are
// made from now (a project's image aside: taskImage): CustomImage if
// set; else OwnImage, but the shared sandbox.DefaultImage, with legacy
// true, while the own one is not on the Docker daemon and the shared one
// is (a workspace from before images were per workspace, until its first
// build). When docker cannot tell (another error than "no such image"),
// the error, with OwnImage: a caller must neither migrate nor replace a
// container on that guess. Each call asks docker (one image inspect, two
// in legacy mode): a build elsewhere (the TUI's runs atl image build)
// moves the workspace at once.
func (a *App) WorkspaceImage(ctx context.Context) (tag string, legacy bool, err error) {
	if c := a.CustomImage(); c != "" {
		return c, false, nil
	}
	own := a.OwnImage()
	if own == sandbox.DefaultImage {
		return own, false, nil
	}
	if _, err := a.imageID(ctx, own); !sandbox.IsNoSuch(err) {
		if err != nil {
			return own, false, fmt.Errorf("task image %s: %s", own, cleanLine(err.Error()))
		}
		return own, false, nil
	}
	switch _, err := a.imageID(ctx, sandbox.DefaultImage); {
	case err == nil:
		return sandbox.DefaultImage, true, nil
	case !sandbox.IsNoSuch(err):
		return own, false, fmt.Errorf("task image %s: %s", sandbox.DefaultImage, cleanLine(err.Error()))
	}
	return own, false, nil
}

// sandboxImage is WorkspaceImage's tag: the image of the containers atl
// makes from the workspace's task image (a login's, the assistant's, the
// learner's).
func (a *App) sandboxImage(ctx context.Context) (string, error) {
	tag, _, err := a.WorkspaceImage(ctx)
	return tag, err
}

// CleanImages removes the workspace's old task images that no container
// uses: those its builds of OwnImage left untagged (dangling) with its
// image.WorkspaceLabel and atl's image.TaskLayerLabel. Never an image
// still tagged (the current one, the shared sandbox.DefaultImage other
// workspaces may run on, a custom image), one without both labels (not
// atl's, or not this workspace's), nor one a container (running or not)
// was made from; docker image rm without -f refuses those too. It runs
// after a build and after a task container is replaced (atl restart, a
// container made anew), for a workspace with its own image only.
// Failures are warnings: nothing waits on it.
func (a *App) CleanImages(ctx context.Context) {
	if !a.ManagedImage() {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	out, err := a.docker()(ctx, "image", "ls", "--no-trunc", "--quiet", "--filter", "dangling=true",
		"--filter", "label="+image.TaskLayerLabel+"=1", "--filter", "label="+image.WorkspaceLabel+"="+a.imageSuffix())
	if err != nil {
		a.warnf(ctx, "list the old task images of workspace %s: %s", a.appliedWorkspace(), cleanLine(err.Error()))
		return
	}
	cands := strings.Fields(out)
	if len(cands) == 0 {
		return
	}
	used, err := a.imagesInUse(ctx)
	if err != nil {
		a.warnf(ctx, "old task images of workspace %s are kept: cannot tell which ones containers use: %s", a.appliedWorkspace(), cleanLine(err.Error()))
		return
	}
	for _, id := range unusedImages(cands, used) {
		_, err := a.docker()(ctx, "image", "rm", id)
		if err != nil && !sandbox.IsNoSuch(err) && !strings.Contains(strings.ToLower(err.Error()), "conflict") {
			a.warnf(ctx, "remove an old task image of workspace %s (%.19s): %s", a.appliedWorkspace(), id, cleanLine(err.Error()))
		}
	}
}

// unusedImages returns the IDs of cands that are not in used, each once,
// in their order.
func unusedImages(cands []string, used map[string]bool) []string {
	var out []string
	seen := map[string]bool{}
	for _, id := range cands {
		if !used[id] && !seen[id] {
			out = append(out, id)
		}
		seen[id] = true
	}
	return out
}

// imagesInUse returns the IDs of the images every container on the Docker
// daemon (running or not) was made from. A container removed between the
// listing and the inspection uses no image: it is skipped.
func (a *App) imagesInUse(ctx context.Context) (map[string]bool, error) {
	out, err := a.docker()(ctx, "ps", "-a", "--no-trunc", "--quiet")
	if err != nil {
		return nil, err
	}
	used := map[string]bool{}
	ids := strings.Fields(out)
	if len(ids) == 0 {
		return used, nil
	}
	inspect := func(ids ...string) (string, error) {
		return a.docker()(ctx, append([]string{"inspect", "--type", "container", "--format", "{{.Image}}"}, ids...)...)
	}
	out, err = inspect(ids...)
	if sandbox.IsNoSuch(err) {
		// One of them is gone, and docker's failure drops what it told
		// of the others: ask for each alone.
		var outs []string
		for _, id := range ids {
			o, err := inspect(id)
			if sandbox.IsNoSuch(err) {
				continue
			}
			if err != nil {
				return nil, err
			}
			outs = append(outs, o)
		}
		if len(outs) == 0 {
			return used, nil
		}
		out, err = strings.Join(outs, "\n"), nil
	}
	if err != nil {
		return nil, err
	}
	for _, id := range strings.Fields(out) {
		used[id] = true
	}
	if len(used) == 0 {
		return nil, errors.New("docker inspect: no image IDs")
	}
	return used, nil
}

// priorImages are the names a task container's image image had before
// (sandbox.Spec.PriorImages): the shared sandbox.DefaultImage for the
// workspace's own image, which replaces it on the first build. Moving
// from one to the other is then a rebuilt image, not a changed spec: what
// a closed session left running is not ended unasked.
func (a *App) priorImages(image string) []string {
	if image != sandbox.DefaultImage && image == a.OwnImage() {
		return []string{sandbox.DefaultImage}
	}
	return nil
}
