package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/andreujuanc/atelier/internal/app"
	"github.com/andreujuanc/atelier/internal/harness"
	"github.com/andreujuanc/atelier/internal/image"
)

// fakeImageDocker puts a docker on PATH that logs its arguments (and the
// stdin of docker build) to dir/log and answers: version, image inspect
// (the images named in $FAKE_IMAGES, space-separated, and those it built;
// the label image.TaskLayerLabel: $FAKE_LABEL, "1" for those it built; the
// ID $FAKE_ID, else sha256:1234), run (the harness probe: $FAKE_PROBE),
// pull and build; image ls lists no image. With $FAKE_CONTAINER_IMAGE every
// task in $ATL_TASKS has a container made from that image: docker ps
// lists them (named atl-<sandbox.ID>, the ID the sha256 of the slug),
// docker inspect takes a name or an ID. It replaces the user atl builds
// for (imageUser).
func fakeImageDocker(t *testing.T) (dir string) {
	t.Helper()
	dir = t.TempDir()
	script := `#!/bin/sh
printf '%s\n' "$*" >> "` + dir + `/log"
sha256() { if command -v sha256sum > /dev/null; then sha256sum; else shasum -a 256; fi; } # macOS: shasum
cid() { printf '%s' "$1" | sha256 | cut -c1-64; }
agent() { printf '%s-%s' "$1" "$(printf '%s' "$ATL_TASKS/$1" | sha256 | cut -c1-6)"; }
case $1 in
version) [ -n "$FAKE_DOWN" ] && { echo "Cannot connect to the Docker daemon" >&2; exit 1; }; echo 29.0 ;;
image)
	[ -n "$FAKE_INSPECT_ERR" ] && { echo "Error response from daemon: $FAKE_INSPECT_ERR" >&2; exit 1; }
	[ "$2" = ls ] && exit 0
	for a; do last=$a; done
	for i in $FAKE_IMAGES; do [ "$i" = "$last" ] && found=1; done
	[ "$last" = "${FAKE_ID:-sha256:1234}" ] && [ -n "$FAKE_IMAGES" ] && found=1
	grep -qxF -- "$last" "` + dir + `/built" 2> /dev/null && found=2
	[ -n "$found" ] || { echo "Error response from daemon: No such image: $last" >&2; exit 1; }
	case $4 in
	*` + image.TaskLayerLabel + `*) if [ "$found" = 2 ]; then echo 1; else echo "$FAKE_LABEL"; fi ;;
	*) echo "${FAKE_ID:-sha256:1234}" ;;
	esac ;;
run) printf '%b' "$FAKE_PROBE" ;;
build) cat > "` + dir + `/stdin"; printf '%s\n' "$3" >> "` + dir + `/built"; echo "Successfully built" ;;
pull) echo pulled ;;
ps)
	case "$*" in *label=atelier.agent*) ;; *) echo "unexpected docker $*" >&2; exit 1 ;; esac
	[ -n "$FAKE_CONTAINER_IMAGE" ] || exit 0
	for t in "$ATL_TASKS"/*/; do
		[ -d "$t" ] || continue
		s=$(basename "$t")
		echo "$(cid "$s") atl-$(agent "$s")"
	done ;;
inspect) shift 5 # --type container --format F
	for x; do
		[ -n "$FAKE_CONTAINER_IMAGE" ] || { echo "Error: No such container: $x" >&2; exit 1; }
		id=$(printf %064d 0) a=${x#atl-} # by name
		for t in "$ATL_TASKS"/*/; do
			s=$(basename "$t")
			if [ "$x" = "$(cid "$s")" ]; then id=$x a=$(agent "$s"); fi # by ID
		done
		printf "%s true %s {\"atelier.agent\":\"%s\"}\n" "$id" "$FAKE_CONTAINER_IMAGE" "$a"
	done ;;
*) echo "unexpected docker $*" >&2; exit 1 ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	old := imageUser
	imageUser = func() (image.User, error) { return image.User{Name: "ana", UID: 1001, GID: 1002}, nil }
	t.Cleanup(func() { imageUser = old })
	return dir
}

// lastBuild is the last docker build in dir's log.
func lastBuild(t *testing.T, dir string) string {
	t.Helper()
	log, _ := os.ReadFile(filepath.Join(dir, "log"))
	build := ""
	for _, l := range strings.Split(string(log), "\n") {
		if strings.HasPrefix(l, "build ") {
			build = l
		}
		if strings.HasPrefix(l, "pull ") {
			t.Errorf("pulled the local base: %s", l)
		}
	}
	return build
}

func TestImageBuildCmd(t *testing.T) {
	setup(t)
	wsInRoot(t)
	dir := fakeImageDocker(t)
	t.Setenv("ATL_SANDBOX", "docker") // the logins task sessions need
	t.Setenv("ATL_SANDBOX_IMAGE", "my-task")
	t.Setenv("FAKE_IMAGES", image.LocalBase)
	old := image.BaseRef
	image.BaseRef = ""
	t.Cleanup(func() { image.BaseRef = old })

	code, out, errs := atl(t, "image", "build", "--agents", "claude-code", "--update")
	if code != 0 {
		t.Fatalf("exit %d: %s %s", code, out, errs)
	}
	build := lastBuild(t, dir)
	for _, want := range []string{"build -t my-task --build-arg BASE=atelier-base --build-arg USERNAME=ana --build-arg UID=1001 --build-arg GID=1002 ",
		"--build-arg INSTALL_CLAUDE=1 --build-arg INSTALL_ANTIGRAVITY=0 --build-arg CLAUDE_REFRESH="} {
		if !strings.Contains(build, want) {
			t.Errorf("docker %s lacks %q", build, want)
		}
	}
	if !strings.HasSuffix(build, " -") {
		t.Errorf("docker %s: not the Dockerfile on stdin", build)
	}
	if stdin, _ := os.ReadFile(filepath.Join(dir, "stdin")); string(stdin) != image.TaskDockerfile {
		t.Error("docker build did not get the task layer")
	}
	for _, want := range []string{"==> base image atelier-base", "Successfully built", "==> built my-task", "Next: atl -w ws harness login claude (Claude Code is not logged in for task sessions)."} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "antigravity") {
		t.Errorf("next steps not just Claude Code's login:\n%s", out)
	}

	// Not a terminal and no --agents: what the image has plus the
	// workspace's harness, without asking. (With agy, the build stops at
	// its version lookup: the fake daemon has no architecture.)
	agyKept := "no Antigravity CLI build for the Docker daemon's architecture"
	t.Setenv("FAKE_PROBE", `claude\nagy\n`)
	if code, out, errs := atl(t, "image", "build"); code != 1 || strings.Contains(out, "Which agent CLIs") || !strings.Contains(errs, agyKept) {
		t.Errorf("no --agents, image with both: exit %d: %s %s", code, out, errs)
	}
	t.Setenv("FAKE_PROBE", `agy\n`)
	t.Setenv("ATL_HARNESS", "claude")
	if code, out, errs := atl(t, "image", "build", "--yes"); code != 1 || !strings.Contains(errs, agyKept) {
		t.Errorf("--yes, agy image, claude preferred: exit %d: %s %s", code, out, errs)
	}
	t.Setenv("FAKE_PROBE", `claude\n`)
	t.Setenv("ATL_HARNESS", "")
	if code, out, errs := atl(t, "image", "build", "--yes"); code != 0 || !strings.Contains(lastBuild(t, dir), "INSTALL_CLAUDE=1 --build-arg INSTALL_ANTIGRAVITY=0 ") {
		t.Errorf("--yes, claude image: exit %d: %s %s", code, out, errs)
	}
	if code, _, errs := atl(t, "image", "build", "--agents", "codex"); code != 2 || !strings.Contains(errs, "--agents: unknown agent harness") {
		t.Errorf("--agents codex: exit %d: %s", code, errs)
	}
	if code, _, errs := atl(t, "image", "build", "--harness", "claude"); code != 2 || !strings.Contains(errs, "unknown flag: --harness") {
		t.Errorf("--harness: exit %d: %s", code, errs)
	}

	// A custom image of that name: refused unless --force.
	t.Setenv("ATL_SANDBOX_IMAGE", "custom:1")
	t.Setenv("FAKE_IMAGES", image.LocalBase+" custom:1")
	if code, _, errs := atl(t, "image", "build", "--agents", "claude"); code != 1 || !strings.Contains(errs, "--force") || strings.Contains(lastBuild(t, dir), "custom:1") {
		t.Errorf("custom image: exit %d: %s", code, errs)
	}
	if code, out, errs := atl(t, "image", "build", "--agents", "claude", "--force"); code != 0 || !strings.Contains(lastBuild(t, dir), "-t custom:1 ") {
		t.Errorf("custom image, --force: exit %d: %s %s", code, out, errs)
	}

	// The workspace's own image: the tables say (--agents enables), with
	// its label; the shared image is not there to move from.
	t.Setenv("ATL_SANDBOX_IMAGE", "")
	if code, out, errs := atl(t, "image", "build", "--agents", "claude"); code != 0 || !strings.Contains(out, "==> enabled Claude Code (claude): [harnesses.claude] in atelier.toml") ||
		!strings.Contains(lastBuild(t, dir), "-t atelier-task-ws ") || !strings.Contains(lastBuild(t, dir), "--build-arg WORKSPACE=ws -") {
		t.Errorf("own image: exit %d: %s %s", code, out, errs)
	}
	if data, _ := os.ReadFile(filepath.Join(os.Getenv("ATL_WORKSPACE"), "atelier.toml")); string(data) != "[harnesses.claude]\n" {
		t.Errorf("atelier.toml: %q", data)
	}
	// Again, without --agents and no terminal: the same, asked nothing.
	if code, out, errs := atl(t, "image", "build"); code != 0 || strings.Contains(out, "enabled") || !strings.Contains(lastBuild(t, dir), "INSTALL_CLAUDE=1 --build-arg INSTALL_ANTIGRAVITY=0 ") {
		t.Errorf("own image again: exit %d: %s %s", code, out, errs)
	}

	// A dev build with no base image: what to do.
	t.Setenv("FAKE_IMAGES", "")
	t.Setenv("ATL_SANDBOX_IMAGE", "other")
	if code, _, errs := atl(t, "image", "build", "--yes"); code != 1 || !strings.Contains(errs, "--base") || !strings.Contains(errs, "./build-images") {
		t.Errorf("no base: exit %d: %s", code, errs)
	}
}

func TestImageStatusCmd(t *testing.T) {
	setup(t)
	fakeImageDocker(t)
	t.Setenv("ATL_SANDBOX_IMAGE", "my-task")
	t.Setenv("FAKE_IMAGES", "my-task "+image.LocalBase)
	t.Setenv("FAKE_LABEL", "1")
	t.Setenv("FAKE_PROBE", `claude\nagy\n`)
	old := image.BaseRef
	image.BaseRef = ""
	t.Cleanup(func() { image.BaseRef = old })

	code, out, errs := atl(t, "image", "status", "--json")
	if code != 0 {
		t.Fatalf("exit %d: %s %s", code, out, errs)
	}
	var st app.ImageStatus
	if err := json.Unmarshal([]byte(out), &st); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if st.Tag != "my-task" || !st.Present || st.ID != "sha256:1234" || len(st.Harnesses) != 2 || st.Harnesses[1] != harness.Antigravity || st.BaseRef != image.LocalBase || st.Err != "" || !st.AtlBuilt {
		t.Errorf("status %+v", st)
	}
	for _, key := range []string{`"tag"`, `"present"`, `"id"`, `"atl_built"`, `"harnesses"`, `"base_ref"`} {
		if !strings.Contains(out, key) {
			t.Errorf("JSON lacks %s: %s", key, out)
		}
	}
	if code, out, _ := atl(t, "image", "status"); code != 0 || !strings.Contains(out, "harnesses: Claude Code (claude), Antigravity (agy)") {
		t.Errorf("status: exit %d: %s", code, out)
	}

	t.Setenv("FAKE_IMAGES", "")
	st = app.ImageStatus{}
	code, out, _ = atl(t, "image", "status", "--json")
	if err := json.Unmarshal([]byte(out), &st); err != nil || code != 1 || st.Present || st.BaseRef != "" || st.Harnesses == nil {
		t.Errorf("missing: exit %d, %+v, %v: %s", code, st, err, out)
	}
}
