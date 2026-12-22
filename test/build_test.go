package e2e

import (
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path"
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
	stub := "#!/bin/sh\nfor a; do last=$a; done\nprintf '[%s]' \"$last\" >> \"$DOCKER_LOG\"\n"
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
	// The last argument of the docker build call: the context, the
	// checkout.
	if got, want := string(data), "["+root+"]"; got != want {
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

// dockerfiles are atelier's Dockerfiles: the repo's (base, build) and
// the task layer atl has built in.
var dockerfiles = []string{"Dockerfile", taskLayer}

// taskLayer is the task layer's Dockerfile (internal/image).
const taskLayer = "internal/image/task.Dockerfile"

// TestDockerfileStages: the repo's Dockerfile has the base stage (what
// releases publish) first, with no user and no agent CLI, then the static
// atl build, and no other stage (the box is gone); the task layer
// (internal/image, tested there) installs the agent CLIs, agy opt-in
// (INSTALL_ANTIGRAVITY=0) with its ANTIGRAVITY_VERSION cache key.
func TestDockerfileStages(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	s := string(data)
	froms := regexp.MustCompile(`(?m)^FROM .*$`).FindAllString(s, -1)
	if len(froms) != 2 || froms[0] != "FROM debian:trixie-slim AS base" || !strings.HasSuffix(froms[1], " AS build") {
		t.Fatalf("the Dockerfile's stages: %q, want base, then build", froms)
	}
	if strings.Contains(s, "TASK_IMAGE") {
		t.Error("the Dockerfile still has TASK_IMAGE (the box's)")
	}
	base := strings.Index(s, "\n"+froms[0]+"\n")
	end := strings.Index(s, "\n"+froms[1]+"\n")
	// What the base stage runs, without its comments.
	var stage strings.Builder
	for _, l := range strings.Split(s[base:end], "\n") {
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
		if !strings.Contains(stage.String(), want) {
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

// TestLatestGo: what builds atl (the workflows' setup-go, the
// Dockerfile's build stage) takes the latest Go, with its security fixes,
// not go.mod's go line (the oldest Go atl builds with: setup-go's
// go-version-file installs exactly that), and ci.yml, which release.yml
// runs first, fails on the known vulnerabilities atl reaches.
func TestLatestGo(t *testing.T) {
	workflows, err := filepath.Glob(filepath.Join("..", ".github", "workflows", "*.y*ml"))
	if err != nil || len(workflows) == 0 {
		t.Fatalf("no workflows (%v)", err)
	}
	steps := 0
	for _, w := range workflows {
		data, err := os.ReadFile(w)
		if err != nil {
			t.Fatal(err)
		}
		found := setupGoSteps(string(data))
		if n := len(regexp.MustCompile(`uses:\s*actions/setup-go@`).FindAllIndex(data, -1)); n != len(found) {
			t.Errorf("%s: %d setup-go steps, %d of them read (each a \"- uses:\" step)", filepath.Base(w), n, len(found))
		}
		for _, step := range found {
			steps++
			if !regexp.MustCompile(`(?m)^\s*go-version:\s*stable\s*$`).MatchString(step) || regexp.MustCompile(`(?m)^\s*go-version-file:`).MatchString(step) {
				t.Errorf("%s: setup-go does not install the latest Go (go-version: stable):\n%s", filepath.Base(w), step)
			}
		}
	}
	if steps == 0 {
		t.Error("no setup-go step found in the workflows")
	}
	ci, err := os.ReadFile(filepath.Join("..", ".github", "workflows", "ci.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`(?m)^\s*run: go run golang\.org/x/vuln/cmd/govulncheck@v[0-9.]+ \./\.\.\.$`).Match(ci) {
		t.Error("ci.yml does not run govulncheck, at a version, on ./...")
	}
	df, err := os.ReadFile(filepath.Join("..", "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	// golang:<Debian release>, no Go version: the latest.
	if m := regexp.MustCompile(`(?m)^FROM golang\S* AS build$`).Find(df); !regexp.MustCompile(`^FROM golang:[a-z]+ AS build$`).Match(m) {
		t.Errorf("the Dockerfile's build stage %q does not take the latest Go (golang:<Debian release>)", m)
	}
}

// TestCIChecks: ci.yml, which every pull request and every release runs,
// fails on a go.mod or go.sum that is not tidy or not what was downloaded,
// on what staticcheck (at a version) finds, on a data race in the tests and
// on what shellcheck finds in any shell script of the repo; and every job
// of every workflow has a time limit (not GitHub's 6 hours).
func TestCIChecks(t *testing.T) {
	ci, err := os.ReadFile(filepath.Join("..", ".github", "workflows", "ci.yml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`go mod tidy -diff`,
		`go mod verify`,
		`go run honnef\.co/go/tools/cmd/staticcheck@v[0-9.]+ \./\.\.\.`,
		`go test -race \./\.\.\.`,
	} {
		if !regexp.MustCompile(`(?m)^\s*(-\s+)?(run:\s+)?` + want + `$`).Match(ci) {
			t.Errorf("ci.yml does not run %s", want)
		}
	}

	m := regexp.MustCompile(`(?m)^\s*run: shellcheck (.+)$`).FindSubmatch(ci)
	if m == nil {
		t.Fatal("ci.yml does not run shellcheck")
	}
	checked := map[string]bool{}
	for _, arg := range strings.Fields(string(m[1])) {
		files, err := filepath.Glob(filepath.Join("..", arg))
		if err != nil || len(files) == 0 {
			t.Errorf("ci.yml shellchecks %s, which is no file (%v)", arg, err)
		}
		for _, f := range files {
			checked[filepath.ToSlash(f)] = true
		}
	}
	scripts := 0
	err = filepath.WalkDir("..", func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && d.Name() == ".git" {
			return filepath.SkipDir
		}
		if !d.Type().IsRegular() {
			return nil
		}
		f, err := os.Open(p)
		if err != nil {
			return err
		}
		head := make([]byte, 128)
		n, _ := io.ReadFull(f, head)
		f.Close()
		if !shellShebang.Match(head[:n]) {
			return nil
		}
		scripts++
		if !checked[filepath.ToSlash(p)] {
			t.Errorf("ci.yml does not shellcheck %s", p)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if scripts == 0 {
		t.Error("no shell script found in the repo")
	}

	workflows, err := filepath.Glob(filepath.Join("..", ".github", "workflows", "*.y*ml"))
	if err != nil || len(workflows) == 0 {
		t.Fatalf("no workflows (%v)", err)
	}
	timeout := regexp.MustCompile(`(?m)^    timeout-minutes: [1-9][0-9]*$`)
	// A job that runs another workflow takes that workflow's jobs' limits
	// (and may not have its own).
	reusable := regexp.MustCompile(`(?m)^    uses: `)
	for _, w := range workflows {
		data, err := os.ReadFile(w)
		if err != nil {
			t.Fatal(err)
		}
		jobs := workflowJobs(string(data))
		if len(jobs) == 0 {
			t.Errorf("%s: no job found", filepath.Base(w))
		}
		for name, job := range jobs {
			if !reusable.MatchString(job) && !timeout.MatchString(job) {
				t.Errorf("%s: job %s has no timeout-minutes", filepath.Base(w), name)
			}
		}
	}
	// The parser itself.
	got := workflowJobs("on: push\njobs:\n  # a\n  a:\n    runs-on: x\n\n  b:\n    uses: ./w.yml\nenv:\n  c: d\n")
	if len(got) != 2 || got["a"] != "    runs-on: x\n\n" || got["b"] != "    uses: ./w.yml\n" {
		t.Errorf("workflowJobs: %q", got)
	}
}

// TestMacOSWorkflow: macos.yml vets, builds and tests atl on a macOS
// runner, with the packages that have code of their own there, and checks
// install.sh's syntax and its CryptoKit signature check
// (TestInstallSwiftVerifier, skipped elsewhere); it is a workflow of its
// own, which release.yml does not run: a failure on macOS holds no
// release up.
func TestMacOSWorkflow(t *testing.T) {
	mac, err := os.ReadFile(filepath.Join("..", ".github", "workflows", "macos.yml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`runs-on: macos-[0-9]+`,
		`run: go vet \./\.\.\.`,
		`run: go test \./internal/nofollow \./internal/sandbox \./internal/update( \S+)*`,
		`run: sh -n site/install\.sh`,
		`run: go test -run '\^TestInstallSwiftVerifier\$' -v \./test`,
	} {
		if !regexp.MustCompile(`(?m)^\s*(-\s+)?` + want + `$`).Match(mac) {
			t.Errorf("macos.yml does not have %s", want)
		}
	}
	release, err := os.ReadFile(filepath.Join("..", ".github", "workflows", "release.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(release), "uses: ./.github/workflows/macos.yml") {
		t.Error("release.yml runs macos.yml: a failure on macOS would hold releases up")
	}
}

// TestPagesWorkflow: pages.yml deploys in a job of its own, after the job
// that uploads site/ (deploy-pages in the upload's job races the upload:
// actions/deploy-pages#451), and uploads site/'s dotfiles (.nojekyll),
// which upload-pages-artifact leaves out unless told otherwise.
func TestPagesWorkflow(t *testing.T) {
	pages, err := os.ReadFile(filepath.Join("..", ".github", "workflows", "pages.yml"))
	if err != nil {
		t.Fatal(err)
	}
	upload, deploy := "", ""
	for name, job := range workflowJobs(string(pages)) {
		if strings.Contains(job, "uses: actions/upload-pages-artifact@") {
			upload = name
		}
		if strings.Contains(job, "uses: actions/deploy-pages@") {
			deploy = name
			if !regexp.MustCompile(`(?m)^    needs: `).MatchString(job) {
				t.Errorf("pages.yml: job %s deploys without needing the upload's job", name)
			}
		}
	}
	if upload == "" || deploy == "" || upload == deploy {
		t.Errorf("pages.yml: uploads in job %q, deploys in job %q: want two jobs", upload, deploy)
	}
	if !regexp.MustCompile(`(?m)^\s+include-hidden-files: true$`).Match(pages) {
		t.Error("pages.yml does not upload site/'s hidden files (site/.nojekyll)")
	}
}

// shellShebang matches a file that starts with a sh, bash or dash shebang.
var shellShebang = regexp.MustCompile(`^#!\s*\S*(/|env\s+)(ba|da)?sh\b`)

// workflowJobs returns the jobs of workflow by name, each the lines
// indented under its name (a workflow's jobs are at two spaces).
func workflowJobs(workflow string) map[string]string {
	key := regexp.MustCompile(`^  ([A-Za-z0-9_-]+):\s*$`)
	jobs := map[string]string{}
	in, name := false, ""
	for _, l := range strings.Split(workflow, "\n") {
		switch {
		case l == "jobs:":
			in = true
		case !in:
		case l != "" && !strings.HasPrefix(l, " ") && !strings.HasPrefix(l, "#"):
			in, name = false, "" // the next top-level key
		case key.MatchString(l):
			name = key.FindStringSubmatch(l)[1]
			jobs[name] = ""
		case name != "":
			jobs[name] += l + "\n"
		}
	}
	return jobs
}

// setupGoStep matches the first line of a step that uses actions/setup-go.
var setupGoStep = regexp.MustCompile(`^\s*-\s+uses:\s*actions/setup-go@`)

// setupGoSteps returns the steps of workflow that use actions/setup-go,
// each with the lines indented under it.
func setupGoSteps(workflow string) []string {
	var steps []string
	lines := strings.Split(workflow, "\n")
	for i, l := range lines {
		if !setupGoStep.MatchString(l) {
			continue
		}
		indent := len(l) - len(strings.TrimLeft(l, " "))
		step := l + "\n"
		for _, next := range lines[i+1:] {
			if strings.TrimSpace(next) != "" && len(next)-len(strings.TrimLeft(next, " ")) <= indent {
				break
			}
			step += next + "\n"
		}
		steps = append(steps, step)
	}
	return steps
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

// TestReleaseSignStep: release.yml's Sign step, run as Actions runs it
// (bash -eo pipefail), removes the signing key it writes to $RUNNER_TEMP
// both when signing succeeds and when it fails (a key release-key.pub
// does not hold).
func TestReleaseSignStep(t *testing.T) {
	if _, err := exec.LookPath("openssl"); err != nil {
		t.Skip("openssl not installed")
	}
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not installed")
	}
	workflow, err := os.ReadFile(filepath.Join("..", ".github", "workflows", "release.yml"))
	if err != nil {
		t.Fatal(err)
	}
	body := stepRun(string(workflow), "Sign")
	if body == "" {
		t.Fatal("release.yml has no Sign step with a run block")
	}
	script, err := os.ReadFile(filepath.Join("..", ".github", "sign-release.sh"))
	if err != nil {
		t.Fatal(err)
	}

	// The checkout the step runs in: the script, a release-key.pub with
	// key.pub only, and the sums to sign.
	dir := t.TempDir()
	for _, d := range []string{".github", "internal/update", "dist", "keys"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, ".github", "sign-release.sh"), script, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"key", "stranger"} {
		pem := filepath.Join(dir, "keys", k+".pem")
		if out, err := exec.Command("openssl", "genpkey", "-algorithm", "ed25519", "-out", pem).CombinedOutput(); err != nil {
			t.Fatalf("openssl genpkey: %v\n%s", err, out)
		}
	}
	pub := filepath.Join(dir, "internal", "update", "release-key.pub")
	if out, err := exec.Command("openssl", "pkey", "-in", filepath.Join(dir, "keys", "key.pem"), "-pubout", "-out", pub).CombinedOutput(); err != nil {
		t.Fatalf("openssl pkey: %v\n%s", err, out)
	}
	if err := os.WriteFile(filepath.Join(dir, "dist", "SHA256SUMS"), []byte(strings.Repeat("ab", 32)+"  atl-linux-arm64\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	for _, c := range []struct {
		key    string
		signed bool
	}{{"key", true}, {"stranger", false}} {
		t.Run(c.key, func(t *testing.T) {
			pem, err := os.ReadFile(filepath.Join(dir, "keys", c.key+".pem"))
			if err != nil {
				t.Fatal(err)
			}
			runnerTemp := t.TempDir()
			cmd := exec.Command("bash", "--noprofile", "--norc", "-eo", "pipefail", "-c", body)
			cmd.Dir = dir
			cmd.Env = append(os.Environ(), "RUNNER_TEMP="+runnerTemp, "TAG=v0.1.1",
				"RELEASE_SIGNING_KEY="+strings.TrimSpace(string(pem)))
			out, err := cmd.CombinedOutput()
			if (err == nil) != c.signed {
				t.Errorf("signed = %v, want %v\n%s", err == nil, c.signed, out)
			}
			left, _ := os.ReadDir(runnerTemp)
			for _, e := range left {
				t.Errorf("left %s in $RUNNER_TEMP", e.Name())
			}
		})
	}
}

// TestReleaseReusesOnlyAttestedBase: release.yml's step that reuses a
// pushed base image, run as Actions runs it, gives its digest on only once
// gh has verified, by that digest, that release.yml made it on main.
func TestReleaseReusesOnlyAttestedBase(t *testing.T) {
	for _, p := range []string{"bash", "jq"} {
		if _, err := exec.LookPath(p); err != nil {
			t.Skip(p + " not installed")
		}
	}
	workflow, err := os.ReadFile(filepath.Join("..", ".github", "workflows", "release.yml"))
	if err != nil {
		t.Fatal(err)
	}
	body := stepRun(string(workflow), "Reuse the base of the same key")
	if body == "" {
		t.Fatal("release.yml has no such step with a run block")
	}
	digest := "sha256:" + strings.Repeat("ab", 32)
	for _, c := range []struct {
		name           string
		pushed, vouch  bool
		output, stdout string
		fails          bool
	}{
		{name: "attested", pushed: true, vouch: true, output: "digest=" + digest + "\n", stdout: "reusing"},
		{name: "not attested", pushed: true, stdout: "::error::", fails: true},
		{name: "none yet", stdout: "building it"},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			stub := func(name, script string) {
				if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+script), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			docker, gh := "exit 1\n", "printf '%s\\n' \"$*\" > '"+filepath.Join(dir, "gh.log")+"'\nexit 1\n"
			if c.pushed {
				docker = "echo '{\"digest\":\"" + digest + "\"}'\n"
			}
			if c.vouch {
				gh = strings.Replace(gh, "exit 1", "exit 0", 1)
			}
			stub("docker", docker)
			stub("gh", gh)
			output := filepath.Join(dir, "output")
			cmd := exec.Command("bash", "--noprofile", "--norc", "-eo", "pipefail", "-c", body)
			cmd.Env = append(os.Environ(), "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"), "KEY=k",
				"BASE_IMAGE=ghcr.io/o/base", "GITHUB_REPOSITORY=o/r", "GITHUB_OUTPUT="+output)
			out, err := cmd.CombinedOutput()
			if (err != nil) != c.fails || !strings.Contains(string(out), c.stdout) {
				t.Errorf("%v\n%s", err, out)
			}
			if got, _ := os.ReadFile(output); string(got) != c.output {
				t.Errorf("output %q, want %q", got, c.output)
			}
			if !c.pushed {
				return
			}
			want := "attestation verify oci://ghcr.io/o/base@" + digest +
				" --repo o/r --signer-workflow o/r/.github/workflows/release.yml --source-ref refs/heads/main\n"
			if got, _ := os.ReadFile(filepath.Join(dir, "gh.log")); string(got) != want {
				t.Errorf("gh %q, want %q", got, want)
			}
		})
	}
}

// stepRun returns the run block of the step of workflow named name, with
// its indentation removed, or "" if there is none.
func stepRun(workflow, name string) string {
	lines := strings.Split(workflow, "\n")
	indent := func(l string) int { return len(l) - len(strings.TrimLeft(l, " ")) }
	for i, l := range lines {
		if strings.TrimSpace(l) != "- name: "+name {
			continue
		}
		step := indent(l)
		for j := i + 1; j < len(lines); j++ {
			r := lines[j]
			if strings.TrimSpace(r) != "" && indent(r) <= step {
				return "" // the next step: this one has no run block
			}
			if strings.TrimSpace(r) != "run: |" {
				continue
			}
			var body strings.Builder
			for _, b := range lines[j+1:] {
				if strings.TrimSpace(b) != "" && indent(b) <= indent(r) {
					break
				}
				if len(b) > indent(r)+2 {
					b = b[indent(r)+2:]
				} else {
					b = strings.TrimLeft(b, " ")
				}
				body.WriteString(b + "\n")
			}
			return body.String()
		}
	}
	return ""
}

// TestReleaseTriggers: a merge that changes only what no release is built
// from (docs, site/, test/, build-images, the pages and image workflows;
// v0.1.7 was such a release) publishes no release, whose binaries would be
// the last one's and which every TUI would still offer with U; a merge that
// changes anything atl is built or released from (cmd/, internal/ and what
// it embeds, go.*, VERSION, the Dockerfile, .github/*.sh, ci.yml,
// release.yml) still does.
func TestReleaseTriggers(t *testing.T) {
	workflow, err := os.ReadFile(filepath.Join("..", ".github", "workflows", "release.yml"))
	if err != nil {
		t.Fatal(err)
	}
	ignores := pathsIgnore(t, string(workflow))
	if len(ignores) == 0 {
		t.Fatal("release.yml's push trigger has no paths-ignore")
	}
	released := func(path string) bool {
		for _, re := range ignores {
			if re.MatchString(path) {
				return false
			}
		}
		return true
	}

	// `git diff --name-only v0.1.6 v0.1.7` and the like.
	for _, p := range []string{
		"README.md", "SPEC.md", "docs/PROGRESS.md", "LICENSE",
		"site/index.html", "site/install.sh", "site/.nojekyll", "site/og.png",
		"test/build_test.go", "test/e2e.sh", "test/stubs/docker", "build-images",
		".github/workflows/pages.yml", ".github/workflows/image.yml", ".github/workflows/macos.yml",
	} {
		if released(p) {
			t.Errorf("a merge that changes only %s is released", p)
		}
	}

	// What the binaries, the base image and the release are made of.
	inputs := []string{"go.mod", "go.sum", "VERSION", "Dockerfile",
		".github/workflows/release.yml", ".github/workflows/ci.yml"}
	scripts, err := filepath.Glob(filepath.Join("..", ".github", "*.sh"))
	if err != nil || len(scripts) == 0 {
		t.Fatalf("no .github/*.sh (%v)", err)
	}
	for _, s := range scripts {
		inputs = append(inputs, ".github/"+filepath.Base(s))
	}
	embed := regexp.MustCompile(`(?m)^//go:embed\s+(.+)$`)
	for _, dir := range []string{"cmd", "internal"} {
		err := filepath.WalkDir(filepath.Join("..", dir), func(p string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			rel, err := filepath.Rel("..", p)
			if err != nil {
				return err
			}
			rel = filepath.ToSlash(rel)
			// atl embeds no Markdown (checked below): notes beside the
			// code may change without a release.
			if !strings.HasSuffix(rel, ".md") {
				inputs = append(inputs, rel)
			}
			if !strings.HasSuffix(rel, ".go") {
				return nil
			}
			src, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			for _, m := range embed.FindAllStringSubmatch(string(src), -1) {
				for _, f := range strings.Fields(m[1]) {
					inputs = append(inputs, path.Join(path.Dir(rel), f))
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range inputs {
		if !released(p) {
			t.Errorf("a merge that changes only %s is not released", p)
		}
	}
}

// pathsIgnore returns release.yml's push paths-ignore patterns as regular
// expressions of the paths they match, as GitHub's filter patterns do: **
// any characters, * any but /. It fails t on any other special character
// (a ! negation, ?, [, +), which it does not implement.
func pathsIgnore(t *testing.T, workflow string) []*regexp.Regexp {
	t.Helper()
	lines := strings.Split(workflow, "\n")
	var res []*regexp.Regexp
	for i, l := range lines {
		if strings.TrimSpace(l) != "paths-ignore:" {
			continue
		}
		for _, item := range lines[i+1:] {
			s := strings.TrimSpace(item)
			if !strings.HasPrefix(s, "- ") {
				break
			}
			pat := strings.Trim(strings.TrimSpace(strings.TrimPrefix(s, "- ")), `"'`)
			if strings.ContainsAny(pat, "!?[+") {
				t.Fatalf("paths-ignore pattern %q: only * and ** are understood here", pat)
			}
			var re strings.Builder
			re.WriteString("^")
			for _, part := range strings.SplitAfter(pat, "**") {
				globstar := strings.HasSuffix(part, "**")
				part = strings.TrimSuffix(part, "**")
				for j, seg := range strings.Split(part, "*") {
					if j > 0 {
						re.WriteString("[^/]*")
					}
					re.WriteString(regexp.QuoteMeta(seg))
				}
				if globstar {
					re.WriteString(".*")
				}
			}
			re.WriteString("$")
			res = append(res, regexp.MustCompile(re.String()))
		}
	}
	return res
}

// agyVersionPipeline matches the pipeline that reads the version of the
// Antigravity CLI's release manifest, from its tr to its head.
var agyVersionPipeline = regexp.MustCompile(`tr ',\{\}' .*? \| head -n 1`)

// TestAgyVersionExtraction: the task layer (the one source of the agy
// install, internal/image/task.Dockerfile; neither the Dockerfile nor
// build-images reads the version) reads the manifest's version by one
// pipeline, and atl's Go port (image.AgyVersion, for atl image build)
// reads what it reads: the first "version" (also in a one-line manifest,
// and before a nested one), only of the characters [0-9A-Za-z._+-], else
// none, which fails the build.
func TestAgyVersionExtraction(t *testing.T) {
	var pipeline string
	for _, f := range []string{taskLayer, "Dockerfile", "build-images"} {
		data, err := os.ReadFile(filepath.Join("..", f))
		if err != nil {
			t.Fatal(err)
		}
		m := agyVersionPipeline.FindAllString(string(data), -1)
		if f != taskLayer {
			if len(m) != 0 {
				t.Errorf("%s reads the agy version too (the task layer's job): %q", f, m)
			}
			continue
		}
		if len(m) != 1 {
			t.Fatalf("%s: %d version pipelines: %q", f, len(m), m)
		}
		pipeline = m[0]
	}
	if image.TaskDockerfile == "" || !strings.Contains(image.TaskDockerfile, pipeline) {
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
		cmd := exec.Command("sh", "-c", pipeline)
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
// the task layer, the base image's repository (image.Repository) in
// release.yml; and every workflow runs its actions pinned by commit.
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
	m := regexp.MustCompile(`(?m)^\s*BASE_IMAGE:\s*(\S+)\s*$`).FindAllStringSubmatch(read(".github/workflows/release.yml"), -1)
	if len(m) != 1 || m[0][1] != image.Repository {
		t.Errorf("release.yml's BASE_IMAGE %q, want one: image.Repository %s", m, image.Repository)
	}
	workflows, err := filepath.Glob(filepath.Join("..", ".github", "workflows", "*.y*ml"))
	if err != nil || len(workflows) == 0 {
		t.Fatalf("no workflows (%v)", err)
	}
	actions := 0
	for _, w := range workflows {
		f := filepath.Base(w)
		all, unpinned := workflowActions(read(filepath.Join(".github", "workflows", f)))
		actions += len(all)
		for _, u := range unpinned {
			t.Errorf("%s: %s is not pinned by commit", f, u)
		}
	}
	if actions == 0 {
		t.Error("no action found in the workflows")
	}
	// The check itself: a tag, a branch or a short SHA is no pin; a
	// workflow of this repository (./) needs none.
	for _, c := range []struct {
		uses   string
		pinned bool
	}{
		{"      - uses: actions/checkout@v4", false},
		{"        uses: docker/login-action@master", false},
		{"      - uses: actions/setup-go@40f1582 # v5.6.0", false},
		{"      - uses: actions/checkout@11d5960a326750d5838078e36cf38b85af677262 # v4.4.0", true},
		{"      - uses: actions/upload-artifact/merge@11d5960a326750d5838078e36cf38b85af677262", true},
		{"    uses: ./.github/workflows/ci.yml", true},
	} {
		if all, unpinned := workflowActions(c.uses + "\n"); len(all) != 1 || (len(unpinned) == 0) != c.pinned {
			t.Errorf("%q: actions %q, unpinned %q", c.uses, all, unpinned)
		}
	}
}

// workflowActions returns the actions a workflow uses (its steps' and its
// jobs' uses:) and, of those, the ones neither pinned by a full commit SHA
// nor of this repository (./).
func workflowActions(workflow string) (all, unpinned []string) {
	uses := regexp.MustCompile(`(?m)^\s*(?:-\s+)?uses:\s*(\S+)`)
	pinned := regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_./-]+@[0-9a-f]{40}$`)
	for _, u := range uses.FindAllStringSubmatch(workflow, -1) {
		all = append(all, u[1])
		if !strings.HasPrefix(u[1], "./") && !pinned.MatchString(u[1]) {
			unpinned = append(unpinned, u[1])
		}
	}
	return all, unpinned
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
