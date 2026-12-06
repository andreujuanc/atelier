// Package image builds atelier's task image without a checkout: the task
// layer (task.Dockerfile, built into atl) on the published base image
// (ghcr.io/andreujuanc/atelier-base, the repo Dockerfile's "base" stage),
// for the user running atl, with the agent CLIs ("harnesses") they pick.
// `atl image build` runs it; see docs/sandbox.md.
package image

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"os/user"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/andreujuanc/atelier/internal/harness"
	"github.com/andreujuanc/atelier/internal/sandbox"
)

// TaskDockerfile is the task layer: built with BASE (the base image), the
// user (USERNAME, UID, GID) and the harnesses (each one's
// Harness.BuildArg: INSTALL_CLAUDE, INSTALL_ANTIGRAVITY), and no build
// context.
//
//go:embed task.Dockerfile
var TaskDockerfile string

// BaseRef is the base image a release of atl builds the task image on:
// the image its release workflow pushed, by digest
// (ghcr.io/andreujuanc/atelier-base@sha256:...), set with
// -ldflags "-X github.com/andreujuanc/atelier/internal/image.BaseRef=...".
// Empty in a dev build, which uses LocalBase.
var BaseRef = ""

// Repository is where releases push the base image.
const Repository = "ghcr.io/andreujuanc/atelier-base"

// LocalBase is the base image ./build-images builds from a checkout (the
// Dockerfile's "base" stage), which a dev build of atl uses.
const LocalBase = sandbox.BaseImage

// AgyManifests is where the Antigravity CLI's release manifests are, one
// per platform (linux_<arch>.json); task.Dockerfile reads the same.
const AgyManifests = "https://antigravity-cli-auto-updater-974169037036.us-central1.run.app/manifests"

// agyVersionLine is a manifest line, as task.Dockerfile's pipeline splits
// it, that holds the version (sed's pattern there, in Go).
var agyVersionLine = regexp.MustCompile(`^[ \t\n\v\f\r]*"version"[ \t\n\v\f\r]*:[ \t\n\v\f\r]*"([0-9A-Za-z._+-]*)"[ \t\n\v\f\r]*$`)

// AgyVersion reads the version of an Antigravity CLI release manifest as
// task.Dockerfile does (tr ','{}' to lines, sed, head -n 1):
// the first "version" whose value is only of [0-9A-Za-z._+-]; "" if none.
func AgyVersion(manifest []byte) string {
	s := strings.Map(func(r rune) rune {
		if r == ',' || r == '{' || r == '}' {
			return '\n'
		}
		return r
	}, string(manifest))
	for _, l := range strings.Split(s, "\n") {
		if m := agyVersionLine.FindStringSubmatch(l); m != nil {
			return m[1]
		}
	}
	return ""
}

// ParseAgents reads a list of agent CLIs (--agents): harness names or
// aliases (internal/harness), or "all", separated by commas and/or blanks;
// in harness.All's order, without repeats.
func ParseAgents(s string) ([]harness.Name, error) {
	want := map[harness.Name]bool{}
	for _, f := range strings.FieldsFunc(s, func(r rune) bool { return r == ',' || unicode.IsSpace(r) }) {
		if strings.EqualFold(f, "all") {
			for _, h := range harness.All() {
				want[h.Name()] = true
			}
			continue
		}
		h, err := harness.Get(f)
		if err != nil {
			return nil, err
		}
		want[h.Name()] = true
	}
	var out []harness.Name
	for _, h := range harness.All() {
		if want[h.Name()] {
			out = append(out, h.Name())
		}
	}
	if len(out) == 0 {
		return nil, errors.New("no agent CLI given (" + agentsHint() + ")")
	}
	return out, nil
}

// agentsHint is what --agents takes, for a message: every harness's name,
// or all ("claude, antigravity or all").
func agentsHint() string {
	var s []string
	for _, h := range harness.All() {
		s = append(s, string(h.Name()))
	}
	return orList(append(s, "all"))
}

// orList joins s as a sentence does: "a", "a or b", "a, b or c".
func orList(s []string) string {
	if len(s) < 2 {
		return strings.Join(s, "")
	}
	return strings.Join(s[:len(s)-1], ", ") + " or " + s[len(s)-1]
}

// AgentChoice is one of AskAgents' numbered answers (and of the same
// question `atl workspace new` asks with the sandbox off).
type AgentChoice struct {
	// Label is what the menu shows: the harness's harness.Label, or
	// "both" for both harnesses.
	Label string
	// Harnesses are the agent CLIs it picks, in harness.All's order.
	Harnesses []harness.Name
}

// AgentChoices are AskAgents' numbered answers, from harness.All: each
// harness on its own, in its order, then both ("both").
func AgentChoices() []AgentChoice {
	var out []AgentChoice
	var both []harness.Name
	for _, h := range harness.All() {
		out = append(out, AgentChoice{Label: harness.Label(h.Name()), Harnesses: []harness.Name{h.Name()}})
		both = append(both, h.Name())
	}
	return append(out, AgentChoice{Label: "both", Harnesses: both})
}

// AskAgents asks on out which agent CLIs the task image gets, reading the
// answer from in: a number of AgentChoices (1 Claude Code, 2 Antigravity,
// 3 both), or names as ParseAgents reads them; Enter is preselect (the
// first choice, Claude Code, when empty). It asks again (at most three
// times) on another answer. It returns ctx's error as soon as ctx is done
// (the line being read is then dropped), and an error at EOF.
func AskAgents(ctx context.Context, in io.Reader, out io.Writer, preselect []harness.Name) ([]harness.Name, error) {
	choices := AgentChoices()
	def := 1
	if len(preselect) > 0 {
		if p, err := ParseAgents(joinAgents(preselect, ",")); err == nil {
			for i, c := range choices {
				if slices.Equal(c.Harnesses, p) {
					def = i + 1
				}
			}
		}
	}
	numbers := make([]string, len(choices))
	fmt.Fprintln(out, "Which agent CLIs should the task image have?")
	for i, c := range choices {
		numbers[i] = strconv.Itoa(i + 1)
		fmt.Fprintf(out, "  %d) %s\n", i+1, c.Label)
	}
	r := newLineReader(in)
	type answer struct {
		line string
		err  error
	}
	for range 3 {
		fmt.Fprintf(out, "Choose %s [%d]: ", orList(numbers), def)
		ch := make(chan answer, 1)
		go func() {
			l, err := r.line()
			ch <- answer{l, err}
		}()
		var a answer
		select {
		case <-ctx.Done():
			fmt.Fprintln(out)
			return nil, ctx.Err()
		case a = <-ch:
		}
		line := strings.TrimSpace(a.line)
		if a.err != nil && line == "" {
			if errors.Is(a.err, io.EOF) {
				fmt.Fprintln(out)
				return nil, errors.New("no answer: pass --agents (" + agentsHint() + ")")
			}
			return nil, a.err
		}
		if line == "" {
			return choices[def-1].Harnesses, nil
		}
		if n, err := strconv.Atoi(line); err == nil && n >= 1 && n <= len(choices) {
			return choices[n-1].Harnesses, nil
		}
		if hs, err := ParseAgents(line); err == nil {
			return hs, nil
		}
		fmt.Fprintf(out, "%q is not %s.\n", line, orList(numbers))
	}
	return nil, errors.New("no valid answer: pass --agents (" + agentsHint() + ")")
}

// joinAgents joins names with sep.
func joinAgents(names []harness.Name, sep string) string {
	s := make([]string, len(names))
	for i, n := range names {
		s[i] = string(n)
	}
	return strings.Join(s, sep)
}

// lineReader reads lines one byte at a time, so that nothing past a line
// is taken from the terminal.
type lineReader struct{ r io.Reader }

func newLineReader(r io.Reader) *lineReader { return &lineReader{r} }

func (l *lineReader) line() (string, error) {
	var b strings.Builder
	buf := make([]byte, 1)
	for b.Len() < 4096 {
		n, err := l.r.Read(buf)
		if n == 1 {
			if buf[0] == '\n' {
				return b.String(), nil
			}
			b.WriteByte(buf[0])
		}
		if err != nil {
			return b.String(), err
		}
	}
	return b.String(), nil
}

// User is who the image is built for: task containers run as them.
type User struct {
	Name     string
	UID, GID int
}

// CurrentUser is the user running atl.
func CurrentUser() (User, error) {
	u, err := user.Current()
	if err != nil {
		return User{}, fmt.Errorf("who runs atl: %w", err)
	}
	return User{Name: u.Username, UID: os.Getuid(), GID: os.Getgid()}, nil
}

// userName is a user name the image's useradd accepts: Debian's default
// NAME_REGEX.
var userName = regexp.MustCompile(`^[a-z_][a-z0-9_-]*[$]?$`)

// Check says why u cannot be the task image's user: root (task containers
// would run as root), or a name the image's useradd refuses. A name the
// base image already has for another UID (root, daemon, nobody…) fails in
// the build, before any big download (task.Dockerfile).
func (u User) Check() error {
	if u.UID == 0 {
		return errors.New("atl runs as root (UID 0): task containers would run as root; run atl as your regular user")
	}
	if u.UID < 0 || u.GID < 0 {
		return fmt.Errorf("user %q: UID %d, GID %d: cannot build an image for them", u.Name, u.UID, u.GID)
	}
	if len(u.Name) > 32 || !userName.MatchString(u.Name) {
		return fmt.Errorf("user name %q: not one the image's useradd accepts (%s, at most 32 characters); run atl as a user whose name is", u.Name, userName)
	}
	return nil
}

// Options is what Build builds.
type Options struct {
	Tag       string         // the task image's name
	Base      string         // --base: the base image; "" → ResolveBase
	Harnesses []harness.Name // the agent CLIs it gets; empty → Claude Code
	// Workspace is the workspace whose own image Tag is (WorkspaceLabel;
	// "" for the shared image or a [sandbox] image).
	Workspace string
	// Update makes the build fetch the current Claude Code (CLAUDE_REFRESH)
	// even if a cached layer has one.
	Update bool
	// Force replaces an image named Tag that atl did not build (no
	// TaskLayerLabel), which Build otherwise refuses (but for
	// sandbox.DefaultImage, which an older build-images built before the label).
	Force bool
	User  User
}

// Builder runs docker for Build. Its zero value calls the docker binary on
// PATH and fetches over HTTP.
type Builder struct {
	// Docker runs short docker commands (inspect, version) and returns
	// their output.
	Docker sandbox.Runner
	// Stream runs docker with stdin (nil: none), its output and errors
	// going to out as they come.
	Stream func(ctx context.Context, stdin io.Reader, out io.Writer, args ...string) error
	// Get fetches url.
	Get func(ctx context.Context, url string) ([]byte, error)
	// Now is the time (CLAUDE_REFRESH of --update).
	Now func() time.Time
	Out io.Writer // progress and docker's output
}

func (b *Builder) docker() sandbox.Runner {
	if b.Docker != nil {
		return b.Docker
	}
	return sandbox.Docker
}

func (b *Builder) stream(ctx context.Context, stdin io.Reader, out io.Writer, args ...string) error {
	if b.Stream != nil {
		return b.Stream(ctx, stdin, out, args...)
	}
	return StreamDocker(ctx, stdin, out, args...)
}

func (b *Builder) out() io.Writer {
	if b.Out != nil {
		return b.Out
	}
	return io.Discard
}

func (b *Builder) now() time.Time {
	if b.Now != nil {
		return b.Now()
	}
	return time.Now()
}

func (b *Builder) get(ctx context.Context, url string) ([]byte, error) {
	if b.Get != nil {
		return b.Get(ctx, url)
	}
	return httpGet(ctx, url)
}

// StreamDocker runs the docker binary with args, stdin (nil: none), its
// output and errors going to out.
func StreamDocker(ctx context.Context, stdin io.Reader, out io.Writer, args ...string) error {
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, out, out
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("docker %s: %w", args[0], err)
	}
	return nil
}

func httpGet(ctx context.Context, url string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s: %s", url, resp.Status)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 1<<20))
}

// NoBaseError is ResolveBase's error for a dev build of atl with no base
// image to build on.
type NoBaseError struct{}

func (NoBaseError) Error() string {
	return "this atl is a development build, which has no published base image built in, and there is no " + LocalBase +
		" image on the Docker daemon: pass --base <image> (e.g. " + Repository + ":<release tag>), " +
		"or run ./build-images in a checkout of atelier (it builds " + LocalBase + ")"
}

// Base is the base image a build uses, and whether to pull it first.
type Base struct {
	Ref  string
	Pull bool
	// Local: the image is on the daemon (a failed pull is then a warning).
	Local bool
}

// ResolveBase picks the base image: override (--base) if given, else
// BaseRef (a release's, by digest), else LocalBase if it is on the daemon,
// else NoBaseError: never a floating tag no one asked for. It is pulled
// first unless it is on the daemon already and pulling cannot change it: a
// digest, or a name with no registry (a local image: a pull would fetch
// whatever Docker Hub has under that name).
func ResolveBase(ctx context.Context, run sandbox.Runner, override string) (Base, error) {
	ref := strings.TrimSpace(override)
	if ref == "" {
		ref = BaseRef
	}
	if ref == "" {
		missing, err := sandbox.ImageMissing(ctx, run, LocalBase)
		if err != nil {
			return Base{}, err
		}
		if missing {
			return Base{}, NoBaseError{}
		}
		return Base{Ref: LocalBase, Local: true}, nil
	}
	if strings.HasPrefix(ref, "-") || strings.ContainsAny(ref, " \t\n") {
		return Base{}, fmt.Errorf("base image %q: not an image reference", ref)
	}
	missing, err := sandbox.ImageMissing(ctx, run, ref)
	if err != nil {
		return Base{}, err
	}
	b := Base{Ref: ref, Local: !missing}
	b.Pull = missing || !(strings.Contains(ref, "@sha256:") || !hasRegistry(ref))
	return b, nil
}

// hasRegistry reports whether ref names a registry: its first path
// component has a dot or a colon, or is localhost (Docker's rule).
func hasRegistry(ref string) bool {
	first, _, ok := strings.Cut(ref, "/")
	return ok && (strings.ContainsAny(first, ".:") || first == "localhost")
}

// BuildArgs is the docker build command line of the task image: the task
// layer from stdin ("-", no context), for user, with the harnesses (each
// harness's Harness.BuildArg, in harness.All's order: 1 if in
// o.Harnesses, else 0). agyVersion is the Antigravity CLI's current
// version (when it is in harnesses), refresh CLAUDE_REFRESH ("" for none).
func BuildArgs(o Options, base, agyVersion, refresh string) []string {
	args := []string{"build", "-t", o.Tag,
		"--build-arg", "BASE=" + base,
		"--build-arg", "USERNAME=" + o.User.Name,
		"--build-arg", "UID=" + strconv.Itoa(o.User.UID),
		"--build-arg", "GID=" + strconv.Itoa(o.User.GID),
	}
	for _, h := range harness.All() {
		install := "0"
		if slices.Contains(o.Harnesses, h.Name()) {
			install = "1"
		}
		args = append(args, "--build-arg", h.BuildArg()+"="+install)
	}
	if agyVersion != "" {
		args = append(args, "--build-arg", "ANTIGRAVITY_VERSION="+agyVersion)
	}
	if refresh != "" {
		args = append(args, "--build-arg", "CLAUDE_REFRESH="+refresh)
	}
	if o.Workspace != "" {
		args = append(args, "--build-arg", "WORKSPACE="+o.Workspace)
	}
	return append(args, "-")
}

// TaskLayerLabel is the label task.Dockerfile gives the task image ("1"):
// the image is atl's (`atl image build`), which Build may
// replace.
const TaskLayerLabel = "dev.atelier.task-layer"

// WorkspaceLabel is the label task.Dockerfile gives, last, a workspace's
// own image (Options.Workspace; empty in others): the old images of a
// workspace, untagged by a rebuild, are found by it (app.CleanImages).
const WorkspaceLabel = "dev.atelier.workspace"

// TaskLayerBuilt reports whether ref is on the Docker daemon (present) and
// has TaskLayerLabel (built).
func TaskLayerBuilt(ctx context.Context, run sandbox.Runner, ref string) (present, built bool, err error) {
	out, err := run(ctx, "image", "inspect", "--format", `{{index .Config.Labels "`+TaskLayerLabel+`"}}`, ref)
	if sandbox.IsNoSuch(err) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	return true, strings.TrimSpace(out) == "1", nil
}

// SharedNote says, for the default task image, that it is shared; "" for
// another name.
func SharedNote(tag string) string {
	if tag != sandbox.DefaultImage {
		return ""
	}
	return sandbox.DefaultImage + " is the shared task image: of atl without a workspace, and of every workspace not yet moved to its own " +
		sandbox.DefaultImage + "-<workspace> (its first atl image build moves it)"
}

// Build builds the task image o.Tag: the base pulled first if it should
// be (ResolveBase), the Antigravity CLI's current version looked up when
// it is wanted (its layer's cache key), then docker
// build of the task layer, docker's output streamed to Out. It checks
// first what it can (the user, an image of that name that is not atl's),
// and afterwards that the image is there. It says what it does as it goes.
func (b *Builder) Build(ctx context.Context, o Options) error {
	if o.Tag == "" || strings.HasPrefix(o.Tag, "-") || strings.ContainsAny(o.Tag, " \t\n") {
		return fmt.Errorf("task image name %q: not an image name", o.Tag)
	}
	if err := o.User.Check(); err != nil {
		return err
	}
	if len(o.Harnesses) == 0 {
		o.Harnesses = []harness.Name{harness.Claude}
	}
	out := b.out()
	present, built, err := TaskLayerBuilt(ctx, b.docker(), o.Tag)
	if err != nil {
		return err
	}
	if present && !built && !o.Force && o.Tag != sandbox.DefaultImage {
		return fmt.Errorf("%s is on the Docker daemon and was not built by atl (no %s label): a custom image? "+
			"atl image build would replace it; pass --force to replace it anyway, or name another image in [sandbox] image ($ATL_SANDBOX_IMAGE)",
			o.Tag, TaskLayerLabel)
	}
	base, err := ResolveBase(ctx, b.docker(), o.Base)
	if err != nil {
		return err
	}
	if base.Pull {
		fmt.Fprintf(out, "==> docker pull %s (the base image)\n", base.Ref)
		var tail tailBuffer
		if err := b.stream(ctx, nil, io.MultiWriter(out, &tail), "pull", base.Ref); err != nil {
			if !base.Local {
				if strings.HasPrefix(base.Ref, Repository) && tail.denied() {
					return fmt.Errorf("pull the base image %s: %w: is %s public? (a new GHCR package is private until made public: README, Releases)", base.Ref, err, Repository)
				}
				return fmt.Errorf("pull the base image %s: %w", base.Ref, err)
			}
			fmt.Fprintf(out, "atl: warning: could not pull %s (%v); building on the copy the Docker daemon has\n", base.Ref, err)
		}
	} else {
		fmt.Fprintf(out, "==> base image %s (on the Docker daemon)\n", base.Ref)
	}
	agyVersion := ""
	if slices.Contains(o.Harnesses, harness.Antigravity) {
		if agyVersion, err = b.agyVersion(ctx); err != nil {
			return err
		}
		fmt.Fprintf(out, "==> Antigravity CLI %s (the current release)\n", agyVersion)
	}
	refresh := ""
	if o.Update {
		refresh = strconv.FormatInt(b.now().Unix(), 10)
	}
	labels := make([]string, len(o.Harnesses))
	for i, n := range o.Harnesses {
		labels[i] = harness.Label(n)
	}
	args := BuildArgs(o, base.Ref, agyVersion, refresh)
	shared := ""
	if note := SharedNote(o.Tag); note != "" {
		shared = "; " + note
	}
	fmt.Fprintf(out, "==> docker %s < task.Dockerfile (task image %s for %s, with %s%s)\n",
		strings.Join(args, " "), o.Tag, o.User.Name, strings.Join(labels, " and "), shared)
	if err := b.stream(ctx, strings.NewReader(TaskDockerfile), out, args...); err != nil {
		return fmt.Errorf("build the task image %s: %w", o.Tag, err)
	}
	// A builder that keeps its result to itself (buildx's docker-container
	// driver without --load) succeeds without an image.
	if missing, err := sandbox.ImageMissing(ctx, b.docker(), o.Tag); err != nil {
		return err
	} else if missing {
		return fmt.Errorf("docker build succeeded but left no image %s on the Docker daemon: is the current builder a buildx docker-container builder? "+
			"use the default one: docker buildx use default", o.Tag)
	}
	fmt.Fprintf(out, "==> built %s\n", o.Tag)
	return nil
}

// tailBuffer keeps the last 4 KiB written to it.
type tailBuffer struct{ b []byte }

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.b = append(t.b, p...)
	if len(t.b) > 4096 {
		t.b = t.b[len(t.b)-4096:]
	}
	return len(p), nil
}

// denied: what was written says the registry refused (a private package
// pulled anonymously).
func (t *tailBuffer) denied() bool {
	s := strings.ToLower(string(t.b))
	return strings.Contains(s, "denied") || strings.Contains(s, "unauthorized")
}

// agyVersion looks up the Antigravity CLI's current version for the
// Docker daemon's platform in its release manifest.
func (b *Builder) agyVersion(ctx context.Context) (string, error) {
	arch, err := b.docker()(ctx, "version", "--format", "{{.Server.Arch}}")
	if err != nil {
		return "", err
	}
	arch = strings.TrimSpace(arch)
	if arch != "amd64" && arch != "arm64" {
		return "", fmt.Errorf("no Antigravity CLI build for the Docker daemon's architecture %q", arch)
	}
	url := AgyManifests + "/linux_" + arch + ".json"
	manifest, err := b.get(ctx, url)
	if err != nil {
		return "", fmt.Errorf("cannot fetch the Antigravity CLI's release manifest (%s): %w", url, err)
	}
	v := AgyVersion(manifest)
	if v == "" {
		return "", fmt.Errorf("no version in the Antigravity CLI's release manifest (%s)", url)
	}
	return v, nil
}
