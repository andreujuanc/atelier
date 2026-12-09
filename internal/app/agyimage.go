package app

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/andreujuanc/atelier/internal/sandbox"
)

// agyImageProbe is $0 of the script that tells whether an image has agy
// (agyImageProbeArgs).
const agyImageProbe = "atl-agy-probe"

// agyImagesFile, in the state dir, remembers imageHasAgy's answers, one
// "<key> <0|1>" line per image and PATH (agyImageKey), at most
// maxAgyImages.
const (
	agyImagesFile = "agy-images"
	maxAgyImages  = 64
)

// agyImageProbeArgs is the docker command (for App.Docker) that prints
// "yes" if image (an image ID) has agy on a session's PATH, else "no": a
// throwaway container of the image, never pulled, with no network. The
// PATH is the harness probe's (harnessProbeArgs): the project's (path, if
// not "") or the image's, after the run dir's bin.
func agyImageProbeArgs(image, path string) []string {
	args := []string{"run", "--rm", "--pull=never", "--network=none"}
	if path != "" {
		args = append(args, "-e", "PATH="+path)
	}
	return append(args, "--entrypoint", "sh", image, "-c",
		`PATH=`+filepath.Dir(sandbox.InBin)+`:$PATH; if command -v agy >/dev/null 2>&1; then echo yes; else echo no; fi`, agyImageProbe)
}

// agyImageKey is the key of imageHasAgy's answer for key (an image ID, or
// "ref:" and the image's name) with the session PATH path: the key alone
// for none, else with a hash of the PATH (which may hold spaces).
func agyImageKey(key, path string) string {
	if path == "" {
		return key
	}
	sum := sha256.Sum256([]byte(path))
	return key + "|" + hex.EncodeToString(sum[:8])
}

// missingImageError is imageHasAgy's error for a task image that is not on
// the Docker daemon: not pulled (an atl image, built for the user),
// or its pull failed.
type missingImageError struct {
	image string
	pull  error // docker pull's error, if it was pulled
}

func (e *missingImageError) Error() string {
	if e.pull != nil {
		return "task image " + e.image + " is not on the Docker daemon and could not be pulled: " + cleanLine(e.pull.Error())
	}
	return "task image " + e.image + " is not on the Docker daemon"
}

// imageHasAgy reports whether the image named image has agy on the session
// PATH path (agyImageProbeArgs), which decides whether a task container of
// it gets the task's agy config dir at ~/.gemini (sandboxSpecFor): a
// container of an image without agy keeps the spec it had before atl knew
// agy, and the image's own ~/.gemini. It is asked of the image once per
// image ID and PATH (a rebuild asks again), and the answer remembered in
// this process and in the state dir (agyImagesFile), by image ID and by
// the image's name. An image not on the daemon is pulled first, as docker
// run would pull it (never an atl image, sandbox.AtlImage, built for the
// user); when that is not possible the last answer for the image's name is
// used (the task's container, if current, is still reused), else it is a
// missingImageError. When docker cannot say (the image's ID or the probe
// fails, or times out), the last answer for the image's name is used;
// without one, the error: the launch fails rather than give the container
// another spec than the next launch would (a container replaced, its
// conversations lost). Errors carry what docker printed on one line,
// without control characters (the probe's container prints part of it).
func (a *App) imageHasAgy(ctx context.Context, image, path string) (bool, error) {
	_, has, err := a.imageAgy(ctx, image, path)
	return has, err
}

// imageAgy is imageHasAgy that also returns the image's ID (imageID, after
// a pull if it took one), "" when docker could not tell it.
func (a *App) imageAgy(ctx context.Context, image, path string) (id string, has bool, err error) {
	refKey := ""
	if image != "" && !strings.ContainsAny(image, " \t\n|") {
		refKey = agyImageKey("ref:"+image, path)
	}
	known := func() (bool, bool) {
		if refKey == "" {
			return false, false
		}
		return a.knownAgyImage(refKey)
	}
	fallback := func(err error) (string, bool, error) {
		if v, ok := known(); ok {
			return id, v, nil
		}
		return id, false, fmt.Errorf("ask whether task image %s has agy: %s", image, cleanLine(err.Error()))
	}
	missing := func(pull error) (string, bool, error) {
		if v, ok := known(); ok {
			return "", v, nil
		}
		return "", false, &missingImageError{image: image, pull: pull}
	}
	id, err = a.imageID(ctx, image)
	if sandbox.IsNoSuch(err) {
		if sandbox.AtlImage(image) {
			return missing(nil)
		}
		if _, perr := a.docker()(ctx, "pull", image); perr != nil {
			return missing(perr)
		}
		if id, err = a.imageID(ctx, image); sandbox.IsNoSuch(err) {
			return missing(nil)
		}
	}
	if err != nil {
		return fallback(err)
	}
	idKey := agyImageKey(id, path)
	if v, ok := a.knownAgyImage(idKey); ok {
		if refKey != "" {
			if old, ok := a.knownAgyImage(refKey); !ok || old != v {
				a.rememberAgyImage(map[string]bool{refKey: v})
			}
		}
		return id, v, nil
	}
	pctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	out, err := a.docker()(pctx, agyImageProbeArgs(id, path)...)
	if err != nil {
		return fallback(err)
	}
	switch v := strings.TrimSpace(out); v {
	case "yes":
		has = true
	case "no":
	default:
		return fallback(fmt.Errorf("unexpected answer %q from its probe", v))
	}
	answers := map[string]bool{idKey: has}
	if refKey != "" {
		answers[refKey] = has
	}
	a.rememberAgyImage(answers)
	return id, has, nil
}

// imageID returns the ID of the image named image (docker image inspect).
func (a *App) imageID(ctx context.Context, image string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	out, err := a.docker()(ctx, "image", "inspect", "--format", "{{.Id}}", image)
	if err != nil {
		return "", err
	}
	id := strings.TrimSpace(out)
	if id == "" || strings.ContainsAny(id, " \t\n|") || strings.HasPrefix(id, "-") {
		return "", fmt.Errorf("docker image inspect: unexpected image ID %q", id)
	}
	return id, nil
}

// knownAgyImage returns imageHasAgy's remembered answer for key
// (agyImageKey): in this process, else in agyImagesFile.
func (a *App) knownAgyImage(key string) (has, ok bool) {
	if v, ok := a.agyImages.Load(key); ok {
		return v.(bool), true
	}
	if v, ok := a.readAgyImages()[key]; ok {
		a.agyImages.Store(key, v)
		return v, true
	}
	return false, false
}

// readAgyImages reads agyImagesFile: key → has agy. A missing or
// unreadable file is empty.
func (a *App) readAgyImages() map[string]bool {
	m := map[string]bool{}
	if a.Paths.StateDir == "" {
		return m
	}
	data, err := os.ReadFile(filepath.Join(a.Paths.StateDir, agyImagesFile))
	if err != nil {
		return m
	}
	for _, l := range strings.Split(string(data), "\n") {
		if key, v, ok := strings.Cut(strings.TrimSpace(l), " "); ok && key != "" && (v == "0" || v == "1") {
			m[key] = v == "1"
		}
	}
	return m
}

// rememberAgyImage records answers (key → has agy) in this process and in
// agyImagesFile, keeping the latest maxAgyImages. A failure to write the
// file only costs a later probe.
func (a *App) rememberAgyImage(answers map[string]bool) {
	for k, v := range answers {
		a.agyImages.Store(k, v)
	}
	if a.Paths.StateDir == "" {
		return
	}
	path := filepath.Join(a.Paths.StateDir, agyImagesFile)
	var lines []string
	if data, err := os.ReadFile(path); err == nil {
		for _, l := range strings.Split(string(data), "\n") {
			l = strings.TrimSpace(l)
			key, _, _ := strings.Cut(l, " ")
			if _, replaced := answers[key]; l != "" && !replaced {
				lines = append(lines, l)
			}
		}
	}
	keys := make([]string, 0, len(answers))
	for k := range answers {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		v := "0"
		if answers[k] {
			v = "1"
		}
		lines = append(lines, k+" "+v)
	}
	if len(lines) > maxAgyImages {
		lines = lines[len(lines)-maxAgyImages:]
	}
	if err := a.Paths.EnsureStateDir(); err != nil {
		return
	}
	_ = writeFileAtomic(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600)
}

// writeFileAtomic replaces path with a file holding data, mode perm: a
// temporary file in path's dir, written, synced and renamed over it.
func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	var rnd [6]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return err
	}
	tmp := filepath.Join(filepath.Dir(path), "."+filepath.Base(path)+".tmp"+hex.EncodeToString(rnd[:]))
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, perm)
	if err != nil {
		return err
	}
	defer os.Remove(tmp) // a no-op after the rename
	werr := func() error {
		if _, err := f.Write(data); err != nil {
			return err
		}
		if err := f.Chmod(perm); err != nil { // past the umask
			return err
		}
		return f.Sync()
	}()
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		return werr
	}
	return os.Rename(tmp, path)
}

// addTrusted adds dir to settings' trustedWorkspaces (a list of exact
