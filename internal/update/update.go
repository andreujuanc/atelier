// Package update finds atl's latest release on GitHub and replaces the
// running binary with it (`atl update`, the TUI's U), and on macOS its
// Linux companion too (sandbox.Companion).
//
// Every merge to main that changes atl (not only its docs, site, tests or
// image, pages and macOS workflows) is released by
// .github/workflows/release.yml: a static Linux binary per architecture, a
// macOS one for Apple Silicon, SHA256SUMS, and SHA256SUMS.sig, an Ed25519
// signature of SignedMessage made with the release key. That key
// is a secret of the repository's "release" environment, which only main
// may use, so a workflow on a pushed task branch cannot sign. Install takes
// a binary only when the signature checks out with a public key built into
// atl (release-key.pub) and the binary's checksum is the signed one.
package update

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"debug/macho"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/andreujuanc/atelier/internal/atomicfile"
	"github.com/andreujuanc/atelier/internal/sandbox"
	"github.com/andreujuanc/atelier/internal/version"
)

// Where releases come from, and what they hold besides the binaries.
const (
	Repo      = "andreujuanc/atelier"
	SumsAsset = "SHA256SUMS"
	SigAsset  = "SHA256SUMS.sig"
)

// CheckVar turns the TUI's background check for a newer release off when
// set to "off" (`atl update` still works).
const CheckVar = "ATL_UPDATE_CHECK"

// CheckEvery is how old the cached result of the TUI's check may be.
const CheckEvery = 6 * time.Hour

// maxBinary bounds a downloaded binary, maxSmall SHA256SUMS.
const (
	maxBinary = 512 << 20
	maxSmall  = 4 << 20
)

// errNotFound is a download GitHub answered with 404 Not Found.
var errNotFound = errors.New("not found")

// CheckEnabled reports whether the TUI checks for newer releases: not for
// a dev build (nothing to compare with), not when $ATL_UPDATE_CHECK=off.
func CheckEnabled() bool {
	return version.Current() != version.Dev && os.Getenv(CheckVar) != "off"
}

// AssetName is the release asset of atl for GOOS goos and GOARCH arch.
func AssetName(goos, arch string) string { return "atl-" + goos + "-" + arch }

// Release is a GitHub release: its tag, and where its assets are.
type Release struct {
	Tag  string
	base string // <web>/<repo>/releases/download/<tag>
}

// URL is where the release's asset name is.
func (r *Release) URL(name string) string { return r.base + "/" + url.PathEscape(name) }

// Updater talks to GitHub's web pages, not its API: the API answers 60
// requests an hour to everyone behind one address, and nothing here needs
// it. The zero value is not usable: see New.
type Updater struct {
	Web   string // GitHub, without a trailing slash
	HTTP  *http.Client
	OS    string // GOOS of the binary to install; not "linux": with a companion
	Arch  string // GOARCH of the binary to install, and of its companion
	Now   func() time.Time
	Cache string // the check's cache file ("" none)
	// Keys are the public keys a release's signature may be made with
	// (ReleaseKeys); none: Install refuses.
	Keys []ed25519.PublicKey
	// CheckBin checks, on Linux, that path is a binary task containers
	// can run (sandbox.CheckStaticBin).
	CheckBin func(path string) error
	// CheckHost checks, on another OS, that path is atl for it and GOARCH
	// arch (CheckMachO).
	CheckHost func(path, arch string) error
	// CheckCompanion checks that bin is a companion of the host's atl
	// hostBin for arch (sandbox.CheckCompanion).
	CheckCompanion func(bin, hostBin, arch string) error
	// RunVersion runs `<path> version` and returns its output.
	RunVersion func(ctx context.Context, path string) (string, error)
}

// New returns the Updater for atelier's GitHub releases.
func New() *Updater {
	return &Updater{
		Web:            "https://github.com",
		HTTP:           &http.Client{Timeout: 5 * time.Minute},
		OS:             runtime.GOOS,
		Arch:           runtime.GOARCH,
		Now:            time.Now,
		Cache:          cachePath(),
		Keys:           ReleaseKeys(),
		CheckBin:       sandbox.CheckStaticBin,
		CheckHost:      CheckMachO,
		CheckCompanion: sandbox.CheckCompanion,
		RunVersion:     runVersion,
	}
}

// cachePath is $XDG_STATE_HOME/atelier/update-check.json (default
// ~/.local/state): one per user, shared by every workspace's TUI.
func cachePath() string {
	dir := os.Getenv("XDG_STATE_HOME")
	if dir == "" || !filepath.IsAbs(dir) {
		home, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		dir = filepath.Join(home, ".local", "state")
	}
	return filepath.Join(dir, "atelier", "update-check.json")
}

// Latest finds the latest release: github.com/<repo>/releases/latest
// redirects to .../releases/tag/<tag> (to .../releases while there is
// none).
func (u *Updater) Latest(ctx context.Context) (*Release, error) {
	page := u.Web + "/" + Repo + "/releases/latest"
	req, err := http.NewRequestWithContext(ctx, "GET", page, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "atl/"+version.Current())
	c := *u.HTTP
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := c.Do(req)
	if err != nil {
		return nil, fmt.Errorf("latest release: %w", err)
	}
	resp.Body.Close()
	loc, err := resp.Location()
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return nil, errors.New("latest release: no release yet")
	case resp.StatusCode < 300 || resp.StatusCode > 399 || err != nil:
		return nil, fmt.Errorf("latest release: GET %s: %s, not a redirect to the release", page, resp.Status)
	}
	escaped, found := strings.CutPrefix(loc.EscapedPath(), "/"+Repo+"/releases/tag/")
	if !found {
		return nil, errors.New("latest release: no release yet")
	}
	tag, err := url.PathUnescape(escaped)
	if err != nil {
		return nil, fmt.Errorf("latest release: %s: %w", loc, err)
	}
	if _, ok := version.Parse(tag); !ok {
		return nil, fmt.Errorf("latest release: tag %q is not a version (vMAJOR.MINOR.PATCH)", tag)
	}
	return &Release{Tag: tag, base: u.Web + "/" + Repo + "/releases/download/" + url.PathEscape(tag)}, nil
}

type cached struct {
	Checked time.Time `json:"checked"`
	Latest  string    `json:"latest"`
}

// Check returns the latest release's tag, from the cache when it is
// younger than maxAge, else from GitHub (then cached).
func (u *Updater) Check(ctx context.Context, maxAge time.Duration) (string, error) {
	if u.Cache != "" {
		if data, err := os.ReadFile(u.Cache); err == nil {
			var c cached
			if json.Unmarshal(data, &c) == nil && c.Latest != "" {
				if age := u.Now().Sub(c.Checked); age >= 0 && age < maxAge {
					return c.Latest, nil
				}
			}
		}
	}
	rel, err := u.Latest(ctx)
	if err != nil {
		return "", err
	}
	u.saveCache(rel.Tag)
	return rel.Tag, nil
}

// saveCache records latest as checked now; failures only cost a request.
func (u *Updater) saveCache(latest string) {
	if u.Cache == "" {
		return
	}
	data, err := json.Marshal(cached{Checked: u.Now().UTC(), Latest: latest})
	if err != nil {
		return
	}
	if os.MkdirAll(filepath.Dir(u.Cache), 0o755) != nil {
		return
	}
	atomicfile.Write(u.Cache, append(data, '\n'), 0o644)
}

// Target is the binary atl update replaces, symlinks resolved: the host's
// atl, which runs hooks and gates, re-executes and, on Linux, task
// containers get ($ATL_BIN, else the running one). On another host its
// Linux companion is replaced too (CompanionTarget).
func Target() (string, error) {
	bin := os.Getenv("ATL_BIN")
	if bin == "" {
		var err error
		if bin, err = os.Executable(); err != nil {
			return "", fmt.Errorf("locate the running atl: %w", err)
		}
	}
	bin, err := filepath.EvalSymlinks(bin)
	if err != nil {
		return "", fmt.Errorf("locate the running atl: %w", err)
	}
	return bin, nil
}

// CompanionTarget is the Linux companion Install replaces along with
// target, on a host that is not Linux: the one installed beside it
// (sandbox.InstalledCompanionPath; a link is followed, as Target follows
// atl's), also when $ATL_CONTAINER_BIN names another for atl to run
// (ContainerBinNote), so that it is current should the variable go. ""
// on Linux.
func (u *Updater) CompanionTarget(target string) string {
	if u.OS == "linux" {
		return ""
	}
	dst := sandbox.InstalledCompanionPath(target, u.Arch)
	if real, err := filepath.EvalSymlinks(dst); err == nil {
		dst = real
	}
	return dst
}

// ContainerBinNote is, once Install has replaced target, what to tell the
// user when task containers run another companion than the one it
// installed: the one $ATL_CONTAINER_BIN names, the user's own (a build of
// their checkout, say), which no release replaces; "" when they run that
// one.
func (u *Updater) ContainerBinNote(target string) string {
	own, installed := os.Getenv(sandbox.ContainerBinVar), u.CompanionTarget(target)
	if own == "" || installed == "" || sameFile(own, installed) {
		return ""
	}
	return fmt.Sprintf("note: $%s is set: task containers run %s, not %s; unset it to run the companion updated here (sessions refuse %s while it is not the same build as atl)",
		sandbox.ContainerBinVar, own, installed, own)
}

// sameFile reports whether paths a and b name the same existing file.
func sameFile(a, b string) bool {
	fa, err := os.Stat(a)
	if err != nil {
		return false
	}
	fb, err := os.Stat(b)
	return err == nil && os.SameFile(fa, fb)
}

// Install replaces target, the host's atl, with rel's build for
// u.OS/u.Arch and, on a host that is not Linux, its Linux companion
// (CompanionTarget) with rel's for u.Arch, once SHA256SUMS carries a
// valid signature for rel.Tag (VerifySums) and each binary's checksum is
// the one it lists. On Linux atl must be a static Linux binary
// (CheckBin); elsewhere a binary for the host (CheckHost), and the
// companion a static Linux binary of the same build (CheckCompanion),
// read as it cannot run there. Then atl must say it is rel.Tag. Each new
// file, synced to disk and given the permissions of the one it replaces,
// replaces it in one rename, once both are checked: running atl
// processes go on with the old ones. atl goes first: should the
// companion's rename fail, the new atl is there to install both again
// (the error says so).
func (u *Updater) Install(ctx context.Context, rel *Release, target string) error {
	sums, err := u.get(ctx, rel.URL(SumsAsset), maxSmall)
	if errors.Is(err, errNotFound) {
		return fmt.Errorf("release %s has no %s", rel.Tag, SumsAsset)
	}
	if err != nil {
		return fmt.Errorf("download %s: %w", SumsAsset, err)
	}
	sig, err := u.get(ctx, rel.URL(SigAsset), 1024)
	if errors.Is(err, errNotFound) {
		return fmt.Errorf("release %s has no %s (it is not signed)", rel.Tag, SigAsset)
	}
	if err != nil {
		return fmt.Errorf("download %s: %w", SigAsset, err)
	}
	if err := VerifySums(u.Keys, rel.Tag, sums, sig); err != nil {
		return fmt.Errorf("release %s: %w", rel.Tag, err)
	}
	linux := u.OS == "linux"
	assets := []asset{{name: AssetName(u.OS, u.Arch), platform: u.OS + "/" + u.Arch, dst: target}}
	if !linux {
		assets = append(assets, asset{name: sandbox.CompanionName(u.Arch), platform: "linux/" + u.Arch, dst: u.CompanionTarget(target)})
	}
	for i := range assets {
		if assets[i].sum, err = sumFor(sums, assets[i].name); err != nil {
			return fmt.Errorf("release %s: %w (no build for %s)", rel.Tag, err, assets[i].platform)
		}
	}

	host := &assets[0]
	if err := u.stage(ctx, rel, host); err != nil {
		return err
	}
	defer host.drop()
	if linux {
		err = u.CheckBin(host.tmp)
	} else {
		err = u.CheckHost(host.tmp, u.Arch)
	}
	if err != nil {
		return fmt.Errorf("release %s: %w", rel.Tag, err)
	}
	// Signed and checked: only now is it ours to run.
	out, err := u.RunVersion(ctx, host.tmp)
	if err != nil {
		return fmt.Errorf("release %s: run its atl version: %w", rel.Tag, err)
	}
	if got := strings.TrimSpace(out); got != rel.Tag {
		return fmt.Errorf("release %s: its atl says it is %q", rel.Tag, got)
	}
	if !linux {
		c := &assets[1]
		if err := os.MkdirAll(filepath.Dir(c.dst), 0o755); err != nil {
			return fmt.Errorf("cannot write %s: %w", c.dst, err)
		}
		if err := u.stage(ctx, rel, c); err != nil {
			return err
		}
		defer c.drop()
		// Its version is the host binary's, which said it is rel.Tag.
		if err := u.CheckCompanion(c.tmp, host.tmp, u.Arch); err != nil {
			return fmt.Errorf("release %s: %s: %w", rel.Tag, c.name, err)
		}
	}
	if err := host.commit(); err != nil {
		return err
	}
	if !linux {
		c := &assets[1]
		if err := c.commit(); err != nil {
			return fmt.Errorf("atl %s is installed at %s, but its Linux companion is not: %w; %s is still the old one, which sessions refuse with the new atl: run `atl update --force` to install both again",
				rel.Tag, host.dst, err, c.dst)
		}
	}
	return nil
}

// asset is a release binary Install puts at dst: its name, the platform
// it is built for, its checksum, and the temp file it is downloaded to.
type asset struct {
	name, platform, sum string
	dst, tmp            string
}

// stage downloads a into a temp file next to its dst, synced to disk and
// given dst's permissions (0755 when there is no dst yet), once its
// checksum is a.sum. On error nothing is left behind.
func (u *Updater) stage(ctx context.Context, rel *Release, a *asset) error {
	tmp, err := os.CreateTemp(filepath.Dir(a.dst), ".atl-update-*")
	if err != nil {
		return fmt.Errorf("cannot write next to %s: %w", a.dst, err)
	}
	a.tmp = tmp.Name()
	ok := false
	defer func() {
		if !ok {
			tmp.Close()
			a.drop()
		}
	}()
	h := sha256.New()
	if err := u.download(ctx, rel.URL(a.name), io.MultiWriter(tmp, h)); err != nil {
		if errors.Is(err, errNotFound) {
			return fmt.Errorf("release %s has no %s (no build for %s)", rel.Tag, a.name, a.platform)
		}
		return fmt.Errorf("download %s: %w", a.name, err)
	}
	// On disk before the rename, so a crash cannot leave dst empty.
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != a.sum {
		return fmt.Errorf("download %s: checksum %s, %s says %s", a.name, got, SumsAsset, a.sum)
	}
	mode := os.FileMode(0o755)
	if fi, err := os.Stat(a.dst); err == nil {
		mode = fi.Mode().Perm()
	}
	if err := os.Chmod(a.tmp, mode); err != nil {
		return err
	}
	ok = true
	return nil
}

// commit renames a's temp file to its dst.
func (a *asset) commit() error {
	if err := os.Rename(a.tmp, a.dst); err != nil {
		return fmt.Errorf("replace %s: %w", a.dst, err)
	}
	a.tmp = ""
	// Best effort: persist the rename itself.
	if d, err := os.Open(filepath.Dir(a.dst)); err == nil {
		d.Sync()
		d.Close()
	}
	return nil
}

// drop removes a's temp file unless commit renamed it.
func (a *asset) drop() {
	if a.tmp != "" {
		os.Remove(a.tmp)
		a.tmp = ""
	}
}

// CheckMachO returns nil if path is a macOS (Mach-O) executable for GOARCH
// arch.
func CheckMachO(path, arch string) error {
	f, err := macho.Open(path)
	if err != nil {
		var fe *macho.FormatError
		if errors.As(err, &fe) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return fmt.Errorf("%s is not a macOS (Mach-O) binary", path)
		}
		return err
	}
	defer f.Close()
	if f.Type != macho.TypeExec {
		return fmt.Errorf("%s is not an executable (Mach-O type %v)", path, f.Type)
	}
	want := map[string]macho.Cpu{"arm64": macho.CpuArm64, "amd64": macho.CpuAmd64}[arch]
	if want == 0 || f.Cpu != want {
		return fmt.Errorf("%s is built for %v, not for %s", path, f.Cpu, arch)
	}
	return nil
}

// sumFor finds name's SHA-256 in a sha256sum listing.
func sumFor(sums []byte, name string) (string, error) {
	sc := bufio.NewScanner(strings.NewReader(string(sums)))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) == 2 && strings.TrimPrefix(f[1], "*") == name {
			if b, err := hex.DecodeString(f[0]); err == nil && len(b) == sha256.Size {
				return strings.ToLower(f[0]), nil
			}
		}
	}
	return "", fmt.Errorf("%s has no checksum for %s", SumsAsset, name)
}

// request GETs addr (following redirects: assets are served from another
// host); 404 is errNotFound.
func (u *Updater) request(ctx context.Context, addr string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", addr, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "atl/"+version.Current())
	resp, err := u.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		if resp.StatusCode == http.StatusNotFound {
			return nil, fmt.Errorf("GET %s: %w", addr, errNotFound)
		}
		return nil, fmt.Errorf("GET %s: %s", addr, resp.Status)
	}
	return resp, nil
}

func (u *Updater) get(ctx context.Context, addr string, limit int64) ([]byte, error) {
	resp, err := u.request(ctx, addr)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("GET %s: more than %d bytes", addr, limit)
	}
	return data, nil
}

func (u *Updater) download(ctx context.Context, addr string, w io.Writer) error {
	resp, err := u.request(ctx, addr)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	n, err := io.Copy(w, io.LimitReader(resp.Body, maxBinary+1))
	if err != nil {
		return err
	}
	if n > maxBinary {
		return fmt.Errorf("more than %d bytes", maxBinary)
	}
	return nil
}

func runVersion(ctx context.Context, path string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, path, "version").Output()
	return string(out), err
}
