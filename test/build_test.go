package e2e

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/andreujuanc/atelier/internal/image"
	"github.com/andreujuanc/atelier/internal/update"
)

// TestBuildImagesUnderCDPATH: build-images run by a relative path, with a
// CDPATH that has "." (cd then prints the directory it changed to), still
// hands docker build the checkout itself as the context.
func TestBuildImagesUnderCDPATH(t *testing.T) {
	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	stub := "#!/bin/sh\nfor a; do last=$a; done\nprintf '[%s]' \"$last\" >> \"$DOCKER_LOG\"\n[ \"$last\" = - ] && cat > /dev/null\nexit 0\n"
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(t.TempDir(), "docker.log")
	cmd := exec.Command("sh", filepath.Join(filepath.Base(root), "build-images"))
	cmd.Dir = filepath.Dir(root)
	cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "CDPATH=.:/", "DOCKER_LOG="+log)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build-images: %v\n%s", err, out)
	}
	data, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	// The last argument of each docker build call: the context (the
	// checkout for the base and the box, none for the task layer).
	if got, want := string(data), "["+root+"][-]["+root+"]"; got != want {
		t.Errorf("build contexts %q, want %q", got, want)
	}
}

// TestDockerfileNoPipeToShell: no RUN of the Dockerfile pipes a download
// into a shell. RUN's sh has no pipefail, so a failed download would run an
// empty script and the build would go on without what it installs.
func TestDockerfileNoPipeToShell(t *testing.T) {
	for _, c := range []struct {
		dockerfile string
		bad        bool
	}{
		{"RUN curl -fsSL https://x/install.sh | bash\n", true},
		{"RUN curl -fsSL https://x/install.sh \\\n    | sh -s -- -y\n", true},
		{"RUN apt-get update \\\n    && wget -qO- https://x/i.sh |\\\n    sudo bash\n", true},
		{"RUN curl -fsSL https://x/i.sh -o /tmp/i.sh \\\n    && bash /tmp/i.sh\n", false},
		{"RUN grep x f | sha256sum -c -\n# curl x | sh\n", false},
	} {
		if got := pipesDownloadToShell(c.dockerfile); (len(got) > 0) != c.bad {
			t.Errorf("pipesDownloadToShell(%q) = %q, want bad %v", c.dockerfile, got, c.bad)
		}
	}
	for _, f := range dockerfiles {
		data, err := os.ReadFile(filepath.Join("..", f))
		if err != nil {
			t.Fatal(err)
		}
		for _, run := range pipesDownloadToShell(string(data)) {
			t.Errorf("%s pipes a download into a shell: %s", f, run)
		}
	}
}

// dockerfiles are atelier's Dockerfiles: the repo's (build, base, box) and
// the task layer atl has built in.
var dockerfiles = []string{"Dockerfile", taskLayer}

// taskLayer is the task layer's Dockerfile (internal/image).
const taskLayer = "internal/image/task.Dockerfile"

// TestDockerfileStages: the repo's Dockerfile has the base stage (what
// releases publish) with no user and no agent CLI, and the box on the task
// image; the task layer (internal/image, tested there) installs the agent
// CLIs, agy opt-in (INSTALL_ANTIGRAVITY=0) with its ANTIGRAVITY_VERSION
// cache key.
func TestDockerfileStages(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	s := string(data)
	base := strings.Index(s, "\nFROM debian:trixie-slim AS base\n")
	box := strings.Index(s, "\nFROM ${TASK_IMAGE} AS box\n")
	if base < 0 || box < base || !strings.HasPrefix(s[strings.Index(s, "\nARG TASK_IMAGE="):], "\nARG TASK_IMAGE=atelier-task\n") ||
		strings.Index(s, "\nARG TASK_IMAGE=") > strings.Index(s, "\nFROM ") {
		t.Fatalf("the Dockerfile lacks the base stage, the box on ${TASK_IMAGE} or the global ARG TASK_IMAGE (base %d, box %d)", base, box)
	}
	// What the base stage runs, without its comments.
	var stage strings.Builder
	for _, l := range strings.Split(s[base:box], "\n") {
		if !strings.HasPrefix(strings.TrimSpace(l), "#") {
			stage.WriteString(l + "\n")
		}
	}
	for _, bad := range []string{"useradd", "USER ", "claude.ai/install.sh", "INSTALL_ANTIGRAVITY", "gnupg"} {
		if strings.Contains(stage.String(), bad) {
			t.Errorf("the base stage has %q", bad)
		}
	}
	for _, want := range []string{"docker-ce-cli docker-compose-plugin", "jq ripgrep unzip zip xz-utils procps", "ARG NODE_MAJOR=26", "corepack enable", "ENV LANG=C.UTF-8"} {
		if !strings.Contains(s[base:box], want) {
			t.Errorf("the base stage lacks %q", want)
		}
	}
	layer, err := os.ReadFile(filepath.Join("..", taskLayer))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(layer), "\nARG INSTALL_ANTIGRAVITY=0\nARG ANTIGRAVITY_VERSION=\nRUN ") {
		t.Error("the task layer does not install agy opt-in, by version")
	}
}

// TestBuildImagesAntigravityVersion: build-images --with-antigravity looks
// up the manifest's current version (curl) for the Docker daemon's
// architecture and passes it, with INSTALL_ANTIGRAVITY=1, to the task
// layer's build;
// a version given as a build arg skips the lookup; a failed lookup fails
// before anything is built.
func TestBuildImagesAntigravityVersion(t *testing.T) {
	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	docker := "#!/bin/sh\nif [ \"$1\" = version ]; then echo arm64; exit 0; fi\nprintf '%s\\n' \"$*\" >> \"$DOCKER_LOG\"\n"
	curl := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$CURL_LOG\"\n[ -n \"$CURL_FAIL\" ] && exit 22\n[ -n \"$CURL_BODY\" ] && { printf '%s\\n' \"$CURL_BODY\"; exit 0; }\n" +
		"printf '{\\n  \"version\": \"1.5.21\",\\n  \"url\": \"https://x/cli.tar.gz\",\\n  \"sha512\": \"ab\"\\n}\\n'\n"
	for name, body := range map[string]string{"docker": docker, "curl": curl} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	run := func(env []string, args ...string) (docker, curl string, err error) {
		t.Helper()
		dir := t.TempDir()
		dlog, clog := filepath.Join(dir, "docker.log"), filepath.Join(dir, "curl.log")
		cmd := exec.Command("sh", append([]string{filepath.Join(root, "build-images")}, args...)...)
		cmd.Env = append(append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "DOCKER_LOG="+dlog, "CURL_LOG="+clog), env...)
		out, err := cmd.CombinedOutput()
		d, _ := os.ReadFile(dlog)
		c, _ := os.ReadFile(clog)
		if err != nil {
			err = fmt.Errorf("%v: %s", err, out)
		}
		return string(d), string(c), err
	}

	d, c, err := run(nil, "--with-antigravity", "--pull")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(c, "/manifests/linux_arm64.json") {
		t.Errorf("curl %q", c)
	}
	builds := strings.Split(strings.TrimSpace(d), "\n")
	if len(builds) != 3 || !strings.HasSuffix(builds[1], " -") {
		t.Fatalf("docker builds %q", d)
	}
	// The task layer's build gets the build args; --pull goes to the
	// base's only (the others start from local images).
	for _, want := range []string{"--build-arg INSTALL_ANTIGRAVITY=1 ", "--build-arg ANTIGRAVITY_VERSION=1.5.21 "} {
		if !strings.Contains(builds[1], want) {
			t.Errorf("docker %s lacks %q", builds[1], want)
		}
	}
	for i, b := range builds {
		if strings.Contains(b, " --pull ") != (i == 0) {
			t.Errorf("docker %s: --pull", b)
		}
		if strings.Contains(b, "--with-antigravity") {
			t.Errorf("docker %s got --with-antigravity", b)
		}
	}

	d, c, err = run(nil, "--with-antigravity", "--build-arg", "ANTIGRAVITY_VERSION=1.5.0")
	if err != nil {
		t.Fatal(err)
	}
	if c != "" || strings.Contains(d, "ANTIGRAVITY_VERSION=1.5.21") || !strings.Contains(d, "--build-arg ANTIGRAVITY_VERSION=1.5.0") {
		t.Errorf("given version: curl %q, docker %q", c, d)
	}

	if d, _, err = run([]string{"CURL_FAIL=1"}, "--with-antigravity"); err == nil || d != "" {
		t.Errorf("failed lookup: %v, docker %q", err, d)
	}
	// A manifest whose version the Dockerfile would not read either.
	if d, _, err = run([]string{`CURL_BODY={"version":"1.0 beta","url":"https://x/a.tar.gz"}`}, "--with-antigravity"); err == nil || d != "" {
		t.Errorf("manifest without a version: %v, docker %q", err, d)
	}
	if d, _, err = run([]string{`CURL_BODY={"version":"7.1","deps":{"version":"2"}}`}, "--with-antigravity"); err != nil || !strings.Contains(d, "ANTIGRAVITY_VERSION=7.1 ") {
		t.Errorf("one-line manifest: %v, docker %q", err, d)
	}

	// Without it: no lookup, no build arg.
	d, c, err = run(nil)
	if err != nil || c != "" || strings.Contains(d, "ANTIGRAVITY") {
		t.Errorf("without --with-antigravity: %v, curl %q, docker %q", err, c, d)
	}
}

// downloadToShell matches curl or wget piped into sh, bash or dash.
var downloadToShell = regexp.MustCompile(`\b(curl|wget)\b[^|;&]*\|\s*(sudo\s+)?(ba|da)?sh\b`)

// pipesDownloadToShell returns the RUN instructions of dockerfile, with
// their continuation lines joined, that pipe a download into a shell.
func pipesDownloadToShell(dockerfile string) []string {
	var bad []string
	var inst strings.Builder
	flush := func() {
		s := strings.TrimSpace(inst.String())
		inst.Reset()
		if f := strings.Fields(s); len(f) > 0 && strings.EqualFold(f[0], "RUN") && downloadToShell.MatchString(s) {
			bad = append(bad, s)
		}
	}
	for _, line := range strings.Split(dockerfile, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue // a comment, also between continuation lines
		}
		if body, ok := strings.CutSuffix(strings.TrimRight(line, " \t"), `\`); ok {
			inst.WriteString(body + " ")
			continue
		}
		inst.WriteString(line)
		flush()
	}
	flush()
	return bad
}

// TestNextVersion: .github/next-version.sh numbers releases from VERSION
// and the tags already there, and refuses a VERSION behind the newest tag.
func TestNextVersion(t *testing.T) {
	script, err := filepath.Abs(filepath.Join("..", ".github", "next-version.sh"))
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name, version string
		tags          []string
		want          string // "" means it must fail
	}{
		{"first", "0.1", nil, "v0.1.0"},
		{"next patch", "0.1", []string{"v0.1.0", "v0.1.1"}, "v0.1.2"},
		{"numeric order", "0.1", []string{"v0.1.9", "v0.1.10", "v0.1.2"}, "v0.1.11"},
		{"new minor", "0.2", []string{"v0.1.7"}, "v0.2.0"},
		{"other tags ignored", "0.2", []string{"v0.1.7", "v0.2.3", "v0.2.x", "v0.2.3-rc1", "nightly"}, "v0.2.4"},
		{"newer line refused", "0.2", []string{"v0.20.1"}, ""},
		{"behind newest", "0.1", []string{"v0.2.0"}, ""},
		{"bad VERSION", "1", nil, ""},
		{"bad VERSION 3 parts", "0.1.2", nil, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			git := func(args ...string) {
				t.Helper()
				cmd := exec.Command("git", args...)
				cmd.Dir = dir
				cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("git %v: %v\n%s", args, err, out)
				}
			}
			git("init", "-q")
			git("commit", "-q", "--allow-empty", "-m", "x")
			for _, tag := range c.tags {
				git("tag", tag)
			}
			if err := os.WriteFile(filepath.Join(dir, "VERSION"), []byte(c.version+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command("sh", script)
			cmd.Dir = dir
			out, err := cmd.Output()
			got := strings.TrimSpace(string(out))
			if c.want == "" {
				if err == nil {
					t.Errorf("printed %q, want a failure", got)
				}
				return
			}
			if err != nil || got != c.want {
				t.Errorf("got %q, %v; want %q", got, err, c.want)
			}
		})
	}
}

// TestSignRelease: .github/sign-release.sh signs with openssl what
// internal/update verifies (with a public key file holding a rotated-out
// key first), and refuses to sign with a key that file does not hold.
func TestSignRelease(t *testing.T) {
	if _, err := exec.LookPath("openssl"); err != nil {
		t.Skip("openssl not installed")
	}
	script, err := filepath.Abs(filepath.Join("..", ".github", "sign-release.sh"))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	run := func(name string, args ...string) error {
		t.Helper()
		cmd := exec.Command(name, args...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Logf("%s %v: %s", name, args, out)
		}
		return err
	}
	for _, k := range []string{"old", "key", "stranger"} {
		if err := run("openssl", "genpkey", "-algorithm", "ed25519", "-out", k+".pem"); err != nil {
			t.Fatal(err)
		}
		if err := run("openssl", "pkey", "-in", k+".pem", "-pubout", "-out", k+".pub"); err != nil {
			t.Fatal(err)
		}
	}
	old, _ := os.ReadFile(filepath.Join(dir, "old.pub"))
	cur, _ := os.ReadFile(filepath.Join(dir, "key.pub"))
	pubs := filepath.Join(dir, "release-key.pub")
	if err := os.WriteFile(pubs, []byte("# comment\n"+string(old)+string(cur)), 0o644); err != nil {
		t.Fatal(err)
	}
	sums := []byte(strings.Repeat("ab", 32) + "  atl-linux-arm64\n")
	if err := os.WriteFile(filepath.Join(dir, "SHA256SUMS"), sums, 0o644); err != nil {
		t.Fatal(err)
	}

	if err := run("sh", script, "key.pem", "v0.1.1", "SHA256SUMS", "SHA256SUMS.sig", pubs); err != nil {
		t.Fatal("signing with a listed key failed")
	}
	sig, err := os.ReadFile(filepath.Join(dir, "SHA256SUMS.sig"))
	if err != nil {
		t.Fatal(err)
	}
	keys, err := update.ParseKeys([]byte("# comment\n" + string(old) + string(cur)))
	if err != nil || len(keys) != 2 {
		t.Fatalf("ParseKeys: %d keys, %v", len(keys), err)
	}
	if err := update.VerifySums(keys, "v0.1.1", sums, sig); err != nil {
		t.Errorf("atl refuses what sign-release.sh signed: %v", err)
	}
	if err := update.VerifySums(keys, "v0.1.2", sums, sig); err == nil {
		t.Error("the signature vouches for another tag")
	}

	os.Remove(filepath.Join(dir, "SHA256SUMS.sig"))
	if err := run("sh", script, "stranger.pem", "v0.1.1", "SHA256SUMS", "SHA256SUMS.sig", pubs); err == nil {
		t.Error("signed with a key release-key.pub does not hold")
	}
	if _, err := os.Stat(filepath.Join(dir, "SHA256SUMS.sig")); err == nil {
		t.Error("left a signature atl would refuse")
	}
}

// agyVersionPipeline matches the pipeline that reads the version of the
// Antigravity CLI's release manifest, from its tr to its head.
var agyVersionPipeline = regexp.MustCompile(`tr ',\{\}' .*? \| head -n 1`)

// TestAgyVersionExtraction: build-images and the task layer (the one
// source of the agy install, internal/image/task.Dockerfile) read the
// manifest's version by the very same pipeline, and atl's Go port
// (image.AgyVersion, for atl image build) reads what it reads: the first
// "version" (also in a one-line manifest, and before a nested one), only
// of the characters [0-9A-Za-z._+-], else none, which fails the build.
func TestAgyVersionExtraction(t *testing.T) {
	var pipelines []string
	for _, f := range []string{"build-images", taskLayer, "Dockerfile"} {
		data, err := os.ReadFile(filepath.Join("..", f))
		if err != nil {
			t.Fatal(err)
		}
		m := agyVersionPipeline.FindAllString(string(data), -1)
		if f == "Dockerfile" {
			if len(m) != 0 {
				t.Errorf("the Dockerfile reads the agy version too (the task layer's job): %q", m)
			}
			continue
		}
		if len(m) != 1 {
			t.Fatalf("%s: %d version pipelines: %q", f, len(m), m)
		}
		pipelines = append(pipelines, m[0])
	}
	if pipelines[0] != pipelines[1] {
		t.Fatalf("build-images and the task layer read the version differently:\n%s\n%s", pipelines[0], pipelines[1])
	}
	if image.TaskDockerfile == "" || !strings.Contains(image.TaskDockerfile, pipelines[1]) {
		t.Error("atl's built-in task layer is not internal/image/task.Dockerfile")
	}
	if !strings.Contains(image.TaskDockerfile, `[ -n "$version" ]`) {
		t.Error("the task layer does not fail on a manifest without a version")
	}
	// The cases image's own tests check AgyVersion with.
	data, err := os.ReadFile(filepath.Join("..", "internal", "image", "testdata", "agy-versions.json"))
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct{ Manifest, Want string }
	if err := json.Unmarshal(data, &cases); err != nil || len(cases) == 0 {
		t.Fatalf("agy-versions.json: %v", err)
	}
	for _, c := range cases {
		cmd := exec.Command("sh", "-c", pipelines[0])
		cmd.Stdin = strings.NewReader(c.Manifest)
		out, err := cmd.Output()
		if err != nil || strings.TrimSuffix(string(out), "\n") != c.Want {
			t.Errorf("%q: version %q, %v; want %q", c.Manifest, out, err, c.Want)
		}
		if got := image.AgyVersion([]byte(c.Manifest)); got != c.Want {
			t.Errorf("%q: image.AgyVersion %q, want %q (as the pipeline)", c.Manifest, got, c.Want)
		}
	}
}

// TestSingleSources: what atl's Go code, the scripts and the workflows
// must say alike: the Antigravity CLI's manifests (image.AgyManifests) in
// the task layer and build-images, the base image's repository
// (image.Repository) in release.yml; and the workflows run docker's
// actions pinned by commit.
func TestSingleSources(t *testing.T) {
	read := func(f string) string {
		t.Helper()
		data, err := os.ReadFile(filepath.Join("..", f))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	if !strings.Contains(read(taskLayer), `"`+image.AgyManifests+`/linux_$arch.json"`) {
		t.Errorf("the task layer does not fetch the manifest from image.AgyManifests (%s)", image.AgyManifests)
	}
	if !strings.Contains(read("build-images"), "\nagy_manifests="+image.AgyManifests+"\n") {
		t.Errorf("build-images does not fetch the manifest from image.AgyManifests (%s)", image.AgyManifests)
	}
	m := regexp.MustCompile(`(?m)^\s*BASE_IMAGE:\s*(\S+)\s*$`).FindAllStringSubmatch(read(".github/workflows/release.yml"), -1)
	if len(m) != 1 || m[0][1] != image.Repository {
		t.Errorf("release.yml's BASE_IMAGE %q, want one: image.Repository %s", m, image.Repository)
	}
	uses := regexp.MustCompile(`(?m)^\s*(?:-\s+)?uses:\s*(docker/\S+)`)
	pinned := regexp.MustCompile(`^docker/[a-z-]+@[0-9a-f]{40}$`)
	for _, f := range []string{"release.yml", "image.yml", "ci.yml"} {
		for _, u := range uses.FindAllStringSubmatch(read(filepath.Join(".github", "workflows", f)), -1) {
			if !pinned.MatchString(u[1]) {
				t.Errorf("%s: %s is not pinned by commit", f, u[1])
			}
		}
	}
}

// TestBaseKey: .github/base-key.sh keys the base image by what its stage
// says: not its comments, not the other stages; no base stage is an error.
func TestBaseKey(t *testing.T) {
	script, err := filepath.Abs(filepath.Join("..", ".github", "base-key.sh"))
	if err != nil {
		t.Fatal(err)
	}
	key := func(dockerfile string) (string, error) {
		t.Helper()
		f := filepath.Join(t.TempDir(), "Dockerfile")
		if err := os.WriteFile(f, []byte(dockerfile), 0o644); err != nil {
			t.Fatal(err)
		}
		out, err := exec.Command("sh", script, f).Output()
		return strings.TrimSpace(string(out)), err
	}
	const df = "ARG TASK_IMAGE=x\nFROM golang AS build\nRUN make\n\nFROM debian AS base\n# what it is\nRUN apt-get install git\n\nENV LANG=C.UTF-8\nFROM ${TASK_IMAGE} AS box\nRUN tmux\n"
	k, err := key(df)
	if err != nil || !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(k) {
		t.Fatalf("key %q, %v", k, err)
	}
	for _, same := range []string{
		strings.Replace(df, "# what it is\n", "# what it is, said better\n\n", 1),
		strings.Replace(df, "RUN make", "RUN make all", 1),
		strings.Replace(df, "RUN tmux", "RUN tmux gh", 1),
	} {
		if got, err := key(same); err != nil || got != k {
			t.Errorf("another key (%s, %v) for\n%s", got, err, same)
		}
	}
	for _, other := range []string{
		strings.Replace(df, "install git", "install git jq", 1),
		strings.Replace(df, "ENV LANG=C.UTF-8", "ENV LANG=C", 1),
		strings.Replace(df, "FROM debian AS base", "FROM debian:13 AS base", 1),
	} {
		if got, err := key(other); err != nil || got == k {
			t.Errorf("the same key (%s, %v) for\n%s", got, err, other)
		}
	}
	if got, err := key("FROM debian\nRUN x\n"); err == nil {
		t.Errorf("no base stage: key %q", got)
	}
	// The repo's own Dockerfile has one.
	if _, err := exec.Command("sh", script, filepath.Join("..", "Dockerfile")).Output(); err != nil {
		t.Errorf("the Dockerfile: %v", err)
	}
}
