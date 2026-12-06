package image

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/andreujuanc/atelier/internal/harness"
)

// instructions returns the instructions of a Dockerfile, continuation
// lines joined, comments and blank lines skipped (as the classic builder's
// parser reads one without heredocs or an escape directive).
func instructions(t *testing.T, df string) []string {
	t.Helper()
	var out []string
	var cur strings.Builder
	for _, line := range strings.Split(df, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "#") || (trimmed == "" && cur.Len() == 0) {
			continue
		}
		if body, ok := strings.CutSuffix(strings.TrimRight(line, " \t"), `\`); ok {
			cur.WriteString(body + " ")
			continue
		}
		cur.WriteString(line)
		out = append(out, strings.TrimSpace(cur.String()))
		cur.Reset()
	}
	if cur.Len() > 0 {
		t.Fatalf("the Dockerfile ends in a continued line: %q", cur.String())
	}
	return out
}

// TestTaskDockerfile: the embedded task layer parses (every instruction a
// known one), starts FROM ${BASE} with no default base, installs agy as the
// repo's Dockerfile did (opt-in, checked, versioned) and Claude Code
// (default on, refreshable), and keeps the task image's environment.
func TestTaskDockerfile(t *testing.T) {
	known := map[string]bool{"ARG": true, "FROM": true, "LABEL": true, "RUN": true, "USER": true, "ENV": true, "WORKDIR": true, "CMD": true}
	ins := instructions(t, TaskDockerfile)
	for _, in := range ins {
		if kw, _, _ := strings.Cut(in, " "); !known[kw] {
			t.Errorf("unexpected instruction %q", in)
		}
	}
	if len(ins) < 2 || ins[0] != "ARG BASE" || ins[1] != "FROM ${BASE}" {
		t.Fatalf("the task layer does not start ARG BASE, FROM ${BASE}: %q", ins[:min(2, len(ins))])
	}
	if strings.Count(TaskDockerfile, "\nFROM ") != 1 {
		t.Error("the task layer has more than one stage")
	}
	var agy, claude string
	for _, in := range ins {
		switch {
		case strings.HasPrefix(in, "RUN ") && strings.Contains(in, "INSTALL_ANTIGRAVITY"):
			agy = in
		case strings.HasPrefix(in, "RUN ") && strings.Contains(in, "INSTALL_CLAUDE"):
			claude = in
		}
	}
	for _, want := range []string{"/manifests/linux_$arch.json", "| sha512sum -c -", "ln -sf antigravity /usr/local/bin/agy",
		`[ -z "$ANTIGRAVITY_VERSION" ] || [ "$version" = "$ANTIGRAVITY_VERSION" ]`, `[ -n "$version" ]`, "tr ',{}' '\\n\\n\\n'"} {
		if !strings.Contains(agy, want) {
			t.Errorf("the Antigravity CLI install lacks %q", want)
		}
	}
	for _, want := range []string{"https://claude.ai/install.sh -o /tmp/claude-install.sh", "bash /tmp/claude-install.sh", "${CLAUDE_REFRESH", `"$HOME/.local/bin/claude" --version`} {
		if !strings.Contains(claude, want) {
			t.Errorf("the Claude Code install lacks %q", want)
		}
	}
	for _, want := range []string{"ARG INSTALL_ANTIGRAVITY=0", "ARG ANTIGRAVITY_VERSION=", "ARG INSTALL_CLAUDE=1", "ARG CLAUDE_REFRESH=",
		"ARG USERNAME=atelier", "ARG UID=1000", "ARG GID=1000", "USER $USERNAME", "WORKDIR /home/$USERNAME", `CMD ["bash", "-l"]`} {
		if !slices.Contains(ins, want) {
			t.Errorf("the task layer lacks %q", want)
		}
	}
	env := ""
	for _, in := range ins {
		if strings.HasPrefix(in, "ENV ") {
			env += in
		}
	}
	for _, want := range []string{"PATH=/home/$USERNAME/.local/bin:$PATH", "NPM_CONFIG_PREFIX=/home/$USERNAME/.local", "COREPACK_ENABLE_DOWNLOAD_PROMPT=0"} {
		if !strings.Contains(env, want) {
			t.Errorf("the task layer's ENV lacks %q", want)
		}
	}
	// The user first (as root, before the big downloads), then agy (root,
	// /usr/local/bin), then Claude Code as the user.
	user := strings.Index(TaskDockerfile, "\nRUN have=")
	agyAt := strings.Index(TaskDockerfile, "\nARG INSTALL_ANTIGRAVITY")
	userSwitch := strings.Index(TaskDockerfile, "\nUSER $USERNAME")
	claudeAt := strings.Index(TaskDockerfile, "\nARG INSTALL_CLAUDE")
	if user < 0 || agyAt < user || userSwitch < agyAt || claudeAt < userSwitch {
		t.Errorf("the task layer does not add the user, then agy as root, then Claude Code as the user (at %d, %d, %d, %d)", user, agyAt, userSwitch, claudeAt)
	}
	// BuildArgs sets each harness's install argument: the layer declares it.
	for _, h := range harness.All() {
		if !slices.ContainsFunc(ins, func(in string) bool { return strings.HasPrefix(in, "ARG "+h.BuildArg()+"=") }) {
			t.Errorf("the task layer lacks ARG %s", h.BuildArg())
		}
	}
	if !slices.Contains(ins, "LABEL "+TaskLayerLabel+"=1") {
		t.Errorf("the task layer lacks LABEL %s=1", TaskLayerLabel)
	}
	var userRun string
	for _, in := range ins {
		if strings.HasPrefix(in, "RUN have=") {
			userRun = in
		}
	}
	for _, want := range []string{`getent passwd "$USERNAME"`, `getent passwd "$UID"`, `getent group "$GID"`, `groupadd -g "$GID" "atl-$GID"`, `useradd -m -u "$UID" -g "$GID" -s /bin/bash "$USERNAME"`} {
		if !strings.Contains(userRun, want) {
			t.Errorf("the user's RUN lacks %q", want)
		}
	}
}

// AgyVersionCases are manifests and the version the shell pipeline reads
// from them, shared with test/build_test.go (which runs the pipeline).
func agyVersionCases(t *testing.T) []struct{ Manifest, Want string } {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "agy-versions.json"))
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct{ Manifest, Want string }
	if err := json.Unmarshal(data, &cases); err != nil || len(cases) == 0 {
		t.Fatalf("testdata/agy-versions.json: %v", err)
	}
	return cases
}

func TestAgyVersion(t *testing.T) {
	for _, c := range agyVersionCases(t) {
		if got := AgyVersion([]byte(c.Manifest)); got != c.Want {
			t.Errorf("AgyVersion(%s) = %q, want %q", c.Manifest, got, c.Want)
		}
	}
}

func TestParseAgents(t *testing.T) {
	both := []harness.Name{harness.Claude, harness.Antigravity}
	for in, want := range map[string][]harness.Name{
		"claude":                {harness.Claude},
		"claude-code":           {harness.Claude},
		"agy":                   {harness.Antigravity},
		"Antigravity":           {harness.Antigravity},
		"agy,claude":            both,
		" claude , antigravity": both,
		"claude antigravity":    both,
		"agy, \tclaude\n":       both,
		"all":                   both,
		"ALL,agy":               both,
		"claude,claude":         {harness.Claude},
	} {
		got, err := ParseAgents(in)
		if err != nil || !slices.Equal(got, want) {
			t.Errorf("ParseAgents(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	for _, in := range []string{"", ",", " , ", "codex", "claude,codex", "claude codex"} {
		if got, err := ParseAgents(in); err == nil {
			t.Errorf("ParseAgents(%q) = %v, want an error", in, got)
		}
	}
}

func TestAskAgents(t *testing.T) {
	ctx := context.Background()
	claude, agy := []harness.Name{harness.Claude}, []harness.Name{harness.Antigravity}
	both := []harness.Name{harness.Claude, harness.Antigravity}
	for _, c := range []struct {
		in        string
		preselect []harness.Name
		want      []harness.Name
		def       string
	}{
		{"1\n", nil, claude, "[1]"},
		{"2\n", nil, agy, "[1]"},
		{"3\n", nil, both, "[1]"},
		{"\n", nil, claude, "[1]"},
		{"\n", agy, agy, "[2]"},
		{"\n", both, both, "[3]"},
		{"\n", []harness.Name{"agy", "claude"}, both, "[3]"},
		{"1\n", both, claude, "[3]"},
		{" 3 \n", nil, both, "[1]"},
		{"agy\n", nil, agy, "[1]"},
		{"claude agy\n", nil, both, "[1]"},
		{"9\nx\n2\n", nil, agy, "[1]"},
		{"3", nil, both, "[1]"}, // no newline before EOF
		{"2\nleft over\n", nil, agy, "[1]"},
	} {
		var out bytes.Buffer
		got, err := AskAgents(ctx, strings.NewReader(c.in), &out, c.preselect)
		if err != nil || !slices.Equal(got, c.want) {
			t.Errorf("AskAgents(%q, %v) = %v, %v; want %v", c.in, c.preselect, got, err, c.want)
		}
		if s := out.String(); !strings.Contains(s, "1) Claude Code (claude)") || !strings.Contains(s, "2) Antigravity (agy)") || !strings.Contains(s, "3) both") ||
			!strings.Contains(s, "Choose 1, 2 or 3 "+c.def+": ") {
			t.Errorf("the question (%v): %q", c.preselect, s)
		}
	}
	for _, in := range []string{"", "x\ny\nz\n"} {
		if got, err := AskAgents(ctx, strings.NewReader(in), io.Discard, nil); err == nil || !strings.Contains(err.Error(), "--agents") {
			t.Errorf("AskAgents(%q) = %v, %v; want an error naming --agents", in, got, err)
		}
	}
	// ctrl-c (ctx done) while waiting for a line that never comes.
	r, w := io.Pipe()
	defer w.Close()
	cctx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() {
		_, err := AskAgents(cctx, r, io.Discard, nil)
		done <- err
	}()
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("cancelled: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("AskAgents did not return when ctx was done")
	}
}

// fakeDocker answers image inspect (images on the daemon: local; their
// TaskLayerLabel: labels) and version, and records every call; Stream
// records streamed calls and their stdin. A build puts its image on the
// daemon, with the label, unless noLoad.
type fakeDocker struct {
	local   map[string]bool
	labels  map[string]string
	arch    string
	pullErr error
	pullOut string
	noLoad  bool
	calls   []string
	stdin   string
}

func (f *fakeDocker) run(_ context.Context, args ...string) (string, error) {
	f.calls = append(f.calls, strings.Join(args, " "))
	switch {
	case len(args) >= 3 && args[0] == "image" && args[1] == "inspect":
		ref := args[len(args)-1]
		if !f.local[ref] {
			return "", errors.New("docker image: Error response from daemon: No such image: " + ref)
		}
		if strings.Contains(args[3], TaskLayerLabel) {
			return f.labels[ref] + "\n", nil
		}
		return "sha256:" + strings.Repeat("a", 64), nil
	case args[0] == "version":
		return f.arch, nil
	}
	return "", fmt.Errorf("unexpected docker %v", args)
}

func (f *fakeDocker) stream(_ context.Context, stdin io.Reader, out io.Writer, args ...string) error {
	f.calls = append(f.calls, strings.Join(args, " "))
	if stdin != nil {
		b, _ := io.ReadAll(stdin)
		f.stdin = string(b)
	}
	fmt.Fprintf(out, "[docker %s]\n", args[0])
	switch args[0] {
	case "pull":
		fmt.Fprint(out, f.pullOut)
		return f.pullErr
	case "build":
		if !f.noLoad {
			if f.local == nil {
				f.local = map[string]bool{}
			}
			if f.labels == nil {
				f.labels = map[string]string{}
			}
			f.local[args[2]], f.labels[args[2]] = true, "1"
		}
	}
	return nil
}

func withBaseRef(t *testing.T, ref string) {
	t.Helper()
	old := BaseRef
	BaseRef = ref
	t.Cleanup(func() { BaseRef = old })
}

const digestRef = Repository + "@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func TestResolveBase(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		name, baseRef, override string
		local                   []string
		want                    Base
		noBase                  bool
	}{
		{name: "dev build, local base", local: []string{LocalBase}, want: Base{Ref: LocalBase, Local: true}},
		{name: "dev build, no base", noBase: true},
		{name: "dev build, no base, not latest", local: []string{Repository + ":latest"}, noBase: true},
		{name: "release, not pulled yet", baseRef: digestRef, want: Base{Ref: digestRef, Pull: true}},
		{name: "release, pulled", baseRef: digestRef, local: []string{digestRef}, want: Base{Ref: digestRef, Local: true}},
		{name: "release ignores a local base", baseRef: digestRef, local: []string{LocalBase}, want: Base{Ref: digestRef, Pull: true}},
		{name: "override wins", baseRef: digestRef, override: "my-base", local: []string{"my-base"}, want: Base{Ref: "my-base", Local: true}},
		{name: "override with a registry tag is pulled", override: "ghcr.io/x/base:1", local: []string{"ghcr.io/x/base:1"}, want: Base{Ref: "ghcr.io/x/base:1", Pull: true, Local: true}},
		{name: "override missing is pulled", override: "my-base", want: Base{Ref: "my-base", Pull: true}},
		{name: "localhost registry", override: "localhost/base", local: []string{"localhost/base"}, want: Base{Ref: "localhost/base", Pull: true, Local: true}},
	} {
		t.Run(c.name, func(t *testing.T) {
			withBaseRef(t, c.baseRef)
			f := &fakeDocker{local: map[string]bool{}}
			for _, l := range c.local {
				f.local[l] = true
			}
			got, err := ResolveBase(ctx, f.run, c.override)
			if c.noBase {
				if !errors.As(err, new(NoBaseError)) || !strings.Contains(err.Error(), "--base") || !strings.Contains(err.Error(), "./build-images") {
					t.Fatalf("got %+v, %v; want a NoBaseError", got, err)
				}
				return
			}
			if err != nil || got != c.want {
				t.Fatalf("got %+v, %v; want %+v", got, err, c.want)
			}
		})
	}
	withBaseRef(t, "")
	if _, err := ResolveBase(ctx, (&fakeDocker{}).run, "--evil"); err == nil {
		t.Error("a base that is a flag")
	}
}

func TestBuildArgs(t *testing.T) {
	o := Options{Tag: "atelier-task", Harnesses: []harness.Name{harness.Antigravity}, User: User{Name: "ana", UID: 1001, GID: 1002}}
	got := strings.Join(BuildArgs(o, "base@sha256:x", "1.2.3", "99"), " ")
	want := "build -t atelier-task --build-arg BASE=base@sha256:x --build-arg USERNAME=ana --build-arg UID=1001 --build-arg GID=1002 " +
		"--build-arg INSTALL_CLAUDE=0 --build-arg INSTALL_ANTIGRAVITY=1 --build-arg ANTIGRAVITY_VERSION=1.2.3 --build-arg CLAUDE_REFRESH=99 -"
	if got != want {
		t.Errorf("BuildArgs:\n got %s\nwant %s", got, want)
	}
	o.Harnesses = []harness.Name{harness.Claude}
	if got := strings.Join(BuildArgs(o, "b", "", ""), " "); !strings.HasSuffix(got, "--build-arg INSTALL_CLAUDE=1 --build-arg INSTALL_ANTIGRAVITY=0 -") {
		t.Errorf("BuildArgs, Claude only: %s", got)
	}
}

func TestBuild(t *testing.T) {
	ctx := context.Background()
	user := User{Name: "ana", UID: 1001, GID: 1002}
	now := func() time.Time { return time.Unix(1700000000, 0) }
	var urls []string
	get := func(_ context.Context, url string) ([]byte, error) {
		urls = append(urls, url)
		return []byte(`{"version": "1.5.21", "url": "https://x/a.tar.gz"}`), nil
	}
	labelInspect := "image inspect --format {{index .Config.Labels \"" + TaskLayerLabel + "\"}} "
	built := func(f *fakeDocker) bool {
		return slices.ContainsFunc(f.calls, func(c string) bool { return strings.HasPrefix(c, "build") })
	}
	pulled := func(f *fakeDocker) bool {
		return slices.ContainsFunc(f.calls, func(c string) bool { return strings.HasPrefix(c, "pull") })
	}

	t.Run("release, both harnesses, update", func(t *testing.T) {
		withBaseRef(t, digestRef)
		urls = nil
		f := &fakeDocker{local: map[string]bool{}, arch: "arm64"}
		var out bytes.Buffer
		b := &Builder{Docker: f.run, Stream: f.stream, Get: get, Now: now, Out: &out}
		err := b.Build(ctx, Options{Tag: "atelier-task", Harnesses: []harness.Name{harness.Claude, harness.Antigravity}, Update: true, User: user})
		if err != nil {
			t.Fatal(err)
		}
		want := []string{
			labelInspect + "atelier-task",
			"image inspect --format {{.Id}} " + digestRef,
			"pull " + digestRef,
			"version --format {{.Server.Arch}}",
			"build -t atelier-task --build-arg BASE=" + digestRef + " --build-arg USERNAME=ana --build-arg UID=1001 --build-arg GID=1002 " +
				"--build-arg INSTALL_CLAUDE=1 --build-arg INSTALL_ANTIGRAVITY=1 --build-arg ANTIGRAVITY_VERSION=1.5.21 --build-arg CLAUDE_REFRESH=1700000000 -",
			"image inspect --format {{.Id}} atelier-task",
		}
		if !slices.Equal(f.calls, want) {
			t.Errorf("docker calls:\n%s\nwant\n%s", strings.Join(f.calls, "\n"), strings.Join(want, "\n"))
		}
		if f.stdin != TaskDockerfile {
			t.Error("docker build did not get the task layer on stdin")
		}
		if !slices.Equal(urls, []string{AgyManifests + "/linux_arm64.json"}) {
			t.Errorf("fetched %q", urls)
		}
		for _, w := range []string{"==> docker pull " + digestRef, "[docker pull]", "Antigravity CLI 1.5.21", "[docker build]", "==> built atelier-task",
			"atelier-task is the task image of every workspace without [sandbox] image"} {
			if !strings.Contains(out.String(), w) {
				t.Errorf("output lacks %q:\n%s", w, out.String())
			}
		}
	})

	t.Run("dev build, local base, default harness", func(t *testing.T) {
		withBaseRef(t, "")
		urls = nil
		f := &fakeDocker{local: map[string]bool{LocalBase: true}}
		var out bytes.Buffer
		b := &Builder{Docker: f.run, Stream: f.stream, Get: get, Now: now, Out: &out}
		if err := b.Build(ctx, Options{Tag: "t", User: user}); err != nil {
			t.Fatal(err)
		}
		last := f.calls[len(f.calls)-2]
		if len(f.calls) != 4 || !strings.Contains(last, "BASE="+LocalBase+" ") || !strings.Contains(last, "INSTALL_CLAUDE=1 --build-arg INSTALL_ANTIGRAVITY=0 -") ||
			strings.Contains(last, "CLAUDE_REFRESH") || len(urls) != 0 {
			t.Errorf("docker calls %q, fetched %q", f.calls, urls)
		}
		if strings.Contains(out.String(), "every workspace") {
			t.Errorf("t is not the shared image: %s", out.String())
		}
	})

	t.Run("dev build, no base", func(t *testing.T) {
		withBaseRef(t, "")
		f := &fakeDocker{local: map[string]bool{}}
		b := &Builder{Docker: f.run, Stream: f.stream, Get: get, Out: io.Discard}
		if err := b.Build(ctx, Options{Tag: "t", User: user}); !errors.As(err, new(NoBaseError)) {
			t.Fatalf("got %v", err)
		}
		if built(f) || pulled(f) {
			t.Errorf("built or pulled: %q", f.calls)
		}
	})

	t.Run("failed pull", func(t *testing.T) {
		withBaseRef(t, "")
		f := &fakeDocker{local: map[string]bool{"ghcr.io/x/b:1": true}, pullErr: errors.New("offline")}
		var out bytes.Buffer
		b := &Builder{Docker: f.run, Stream: f.stream, Get: get, Out: &out}
		if err := b.Build(ctx, Options{Tag: "t", Base: "ghcr.io/x/b:1", User: user}); err != nil {
			t.Fatalf("a local copy: %v", err)
		}
		if !strings.Contains(out.String(), "could not pull ghcr.io/x/b:1") {
			t.Errorf("no warning: %s", out.String())
		}
		f = &fakeDocker{local: map[string]bool{}, pullErr: errors.New("offline")}
		b = &Builder{Docker: f.run, Stream: f.stream, Get: get, Out: io.Discard}
		if err := b.Build(ctx, Options{Tag: "t", Base: "ghcr.io/x/b:1", User: user}); err == nil || !strings.Contains(err.Error(), "offline") || strings.Contains(err.Error(), "public") {
			t.Fatalf("no local copy: %v", err)
		}
		if built(f) {
			t.Error("built without a base")
		}
	})

	t.Run("private base package", func(t *testing.T) {
		withBaseRef(t, digestRef)
		for _, msg := range []string{"Error response from daemon: denied\n", "unauthorized: authentication required\n"} {
			f := &fakeDocker{local: map[string]bool{}, pullErr: errors.New("exit status 1"), pullOut: msg}
			b := &Builder{Docker: f.run, Stream: f.stream, Get: get, Out: io.Discard}
			err := b.Build(ctx, Options{Tag: "t", User: user})
			if err == nil || !strings.Contains(err.Error(), "is "+Repository+" public?") || !strings.Contains(err.Error(), "private until made public") {
				t.Errorf("%q: %v", msg, err)
			}
		}
		// Another registry's denial says nothing of GHCR.
		f := &fakeDocker{local: map[string]bool{}, pullErr: errors.New("exit status 1"), pullOut: "denied\n"}
		b := &Builder{Docker: f.run, Stream: f.stream, Get: get, Out: io.Discard}
		if err := b.Build(ctx, Options{Tag: "t", Base: "registry.example/b:1", User: user}); err == nil || strings.Contains(err.Error(), "public") {
			t.Errorf("another registry: %v", err)
		}
	})

	t.Run("no image after the build", func(t *testing.T) {
		withBaseRef(t, "")
		f := &fakeDocker{local: map[string]bool{LocalBase: true}, noLoad: true}
		b := &Builder{Docker: f.run, Stream: f.stream, Get: get, Out: io.Discard}
		if err := b.Build(ctx, Options{Tag: "t", User: user}); err == nil || !strings.Contains(err.Error(), "left no image t") || !strings.Contains(err.Error(), "docker buildx use default") {
			t.Fatalf("got %v", err)
		}
	})

	t.Run("an image atl did not build", func(t *testing.T) {
		withBaseRef(t, "")
		for _, c := range []struct {
			tag, label string
			force, ok  bool
		}{
			{"mine:1", "", false, false},
			{"mine:1", "", true, true},
			{"mine:1", "1", false, true},
			{"atelier-task", "", false, true}, // build-images built it before the label
		} {
			f := &fakeDocker{local: map[string]bool{LocalBase: true, c.tag: true}, labels: map[string]string{c.tag: c.label}}
			b := &Builder{Docker: f.run, Stream: f.stream, Get: get, Out: io.Discard}
			err := b.Build(ctx, Options{Tag: c.tag, Force: c.force, User: user})
			if c.ok != (err == nil) || c.ok != built(f) {
				t.Errorf("%+v: %v, docker %q", c, err, f.calls)
			}
			if !c.ok && (!strings.Contains(err.Error(), "--force") || pulled(f) || len(f.calls) != 1) {
				t.Errorf("%+v: %v, docker %q", c, err, f.calls)
			}
		}
	})

	t.Run("agy lookup fails", func(t *testing.T) {
		withBaseRef(t, "")
		for _, c := range []struct {
			arch string
			body string
		}{{"riscv64", ""}, {"amd64", `{"version":"1 beta"}`}} {
			f := &fakeDocker{local: map[string]bool{LocalBase: true}, arch: c.arch}
			get := func(context.Context, string) ([]byte, error) { return []byte(c.body), nil }
			b := &Builder{Docker: f.run, Stream: f.stream, Get: get, Out: io.Discard}
			if err := b.Build(ctx, Options{Tag: "t", Harnesses: []harness.Name{harness.Antigravity}, User: user}); err == nil {
				t.Errorf("%s %s: built", c.arch, c.body)
			}
			if built(f) {
				t.Errorf("%s: docker build ran", c.arch)
			}
		}
	})

	t.Run("bad names and users", func(t *testing.T) {
		withBaseRef(t, "")
		f := &fakeDocker{local: map[string]bool{LocalBase: true}}
		b := &Builder{Docker: f.run, Stream: f.stream, Out: io.Discard}
		for _, o := range []Options{
			{Tag: "-q", User: user},
			{Tag: "", User: user},
			{Tag: "t", User: User{Name: "a b", UID: 1000, GID: 1000}},
			{Tag: "t", User: User{Name: "Ana", UID: 1000, GID: 1000}},
			{Tag: "t", User: User{Name: "1ana", UID: 1000, GID: 1000}},
			{Tag: "t", User: User{Name: "ana.b", UID: 1000, GID: 1000}},
			{Tag: "t", User: User{Name: "", UID: 1000, GID: 1000}},
			{Tag: "t", User: User{Name: strings.Repeat("a", 33), UID: 1000, GID: 1000}},
			{Tag: "t", User: User{Name: "root", UID: 0, GID: 0}},
			{Tag: "t", User: User{Name: "ana", UID: -1, GID: 1000}},
		} {
			if err := b.Build(ctx, o); err == nil {
				t.Errorf("%+v: built", o)
			}
		}
		if len(f.calls) != 0 {
			t.Errorf("docker calls %q", f.calls)
		}
		if err := (User{Name: "root", UID: 0}).Check(); err == nil || !strings.Contains(err.Error(), "regular user") {
			t.Errorf("root: %v", err)
		}
		for _, u := range []User{{Name: "ana", UID: 1000, GID: 1000}, {Name: "_svc-1$", UID: 999, GID: 0}, {Name: "a_b-c", UID: 1, GID: 1}} {
			if err := u.Check(); err != nil {
				t.Errorf("%+v: %v", u, err)
			}
		}
	})
}
