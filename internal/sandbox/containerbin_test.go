package sandbox

import (
	"debug/elf"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"runtime/debug"
	"strings"
	"testing"

	"github.com/andreujuanc/atelier/internal/version"
)

// buildFake builds an empty Go program for goos/goarch, static, with
// ldflags, and returns its path: a binary with real build info.
func buildFake(t *testing.T, src, goos, goarch, ldflags string) string {
	t.Helper()
	out := filepath.Join(t.TempDir(), "atl-"+goos+"-"+goarch)
	cmd := exec.Command("go", "build", "-buildmode=exe", "-ldflags="+ldflags, "-o", out, ".")
	cmd.Dir = src
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS="+goos, "GOARCH="+goarch, "GOFLAGS=", "GOWORK=off")
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build for %s/%s: %v\n%s", goos, goarch, err, b)
	}
	return out
}

// TestCheckCompanion: a companion passes when it is a static Linux binary
// for the daemon's architecture and the same build as the host atl, read
// from their build info (the host's a Mach-O one), not by running them.
func TestCheckCompanion(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go not installed")
	}
	src := t.TempDir()
	for name, data := range map[string]string{
		"go.mod":  "module fake\n\ngo 1.21\n",
		"main.go": "package main\n\nfunc main() {}\n",
	} {
		if err := os.WriteFile(filepath.Join(src, name), []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	x := func(v string) string { return "-s -w -X " + versionVar + "=" + v }
	host := buildFake(t, src, "darwin", "arm64", x("v1.0.0"))
	same := buildFake(t, src, "linux", "arm64", x("v1.0.0"))
	other := buildFake(t, src, "linux", "arm64", x("v1.0.1"))

	if err := CheckCompanion(same, host, "arm64"); err != nil {
		t.Errorf("same build: %v", err)
	}
	for _, c := range []struct {
		name, bin, arch, want string
	}{
		{"other version", other, "arm64", other + " is not the same build as " + host + " (version v1.0.1, not v1.0.0)"},
		{"other arch", same, "amd64", same + " is built for linux/arm64, but the Docker daemon runs linux/amd64"},
		{"the host binary", host, "arm64", host + " is not a Linux (ELF) binary"},
		{"missing", filepath.Join(src, "nothing"), "arm64", "does not exist"},
	} {
		if err := CheckCompanion(c.bin, host, c.arch); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", c.name, err, c.want)
		}
	}
	if runtime.GOARCH != "arm64" {
		if err := CheckCompanion(same, host, ""); err == nil || !strings.Contains(err.Error(), "linux/"+runtime.GOARCH) {
			t.Errorf("no daemon arch, GOARCH %s: %v", runtime.GOARCH, err)
		}
	}

	// A static ELF binary without Go's build info.
	fake := filepath.Join(t.TempDir(), "fake")
	fakeELF(t, fake, elf.ET_EXEC, []elf.ProgType{elf.PT_LOAD}, "")
	if err := CheckCompanion(fake, host, "amd64"); err == nil || !strings.Contains(err.Error(), fake+": no Go build info") {
		t.Errorf("no build info: %v", err)
	}
}

// TestSameBuild: what tells two builds apart, and the first difference is
// the one reported.
func TestSameBuild(t *testing.T) {
	parse := func(s string) *debug.BuildInfo {
		t.Helper()
		// ParseBuildInfo leaves the go line to the caller.
		goLine, rest, _ := strings.Cut(s, "\n")
		bi, err := debug.ParseBuildInfo(rest)
		if err != nil {
			t.Fatal(err)
		}
		bi.GoVersion = strings.TrimPrefix(goLine, "go\t")
		return bi
	}
	const base = "go\tgo1.25.5\npath\tgithub.com/andreujuanc/atelier/cmd/atl\nmod\tgithub.com/andreujuanc/atelier\t(devel)\t\n" +
		"dep\tgithub.com/spf13/cobra\tv1.10.2\th1:x=\n"
	const vcs = "build\tvcs=git\nbuild\tvcs.revision=1111111111111111111111111111111111111111\nbuild\tvcs.modified=false\n"
	darwin := parse(base + "build\tGOOS=darwin\nbuild\tGOARCH=arm64\n" + vcs)
	for _, c := range []struct {
		name, info, want string // want "": the same build
	}{
		{"same, other platform and build mode", base + "build\t-buildmode=exe\nbuild\tGOOS=linux\nbuild\tGOARCH=arm64\n" + vcs, ""},
		{"other revision", base + strings.ReplaceAll(vcs, "1111", "2222"), "(revision 2222222222222222222222222222222222222222, not 1111111111111111111111111111111111111111)"},
		{"no revision", base, "(revision none, not 1111111111111111111111111111111111111111)"},
		{"modified", base + strings.Replace(vcs, "modified=false", "modified=true", 1), "(modified tree true, not false)"},
		{"other Go", strings.Replace(base, "go1.25.5", "go1.26.0", 1) + vcs, "(Go go1.26.0, not go1.25.5)"},
		{"other module", strings.Replace(base, "v1.10.2", "v1.10.3", 1) + vcs, "(module github.com/spf13/cobra v1.10.3, not v1.10.2)"},
		{"a module of its platform's only", base + "dep\tgithub.com/mattn/go-isatty\tv0.0.20\th1:y=\n" + vcs, ""},
		{"a version", base + "build\t-ldflags=\"-X " + versionVar + "=v0.2.0\"\n" + vcs, "(version v0.2.0, not none)"},
	} {
		err := sameBuild("host", "bin", darwin, parse(c.info))
		if c.want == "" {
			if err != nil {
				t.Errorf("%s: %v", c.name, err)
			}
			continue
		}
		if err == nil || err.Error() != "bin is not the same build as host "+c.want {
			t.Errorf("%s: %v, want %q", c.name, err, c.want)
		}
	}
}

func TestLdflagsVersion(t *testing.T) {
	for ldflags, want := range map[string]string{
		"":                             "",
		"-s -w":                        "",
		"-X " + versionVar + "=v0.1.4": "v0.1.4",
		"-s -w -X=" + versionVar + "=v0.1.4 -X a.B=c": "v0.1.4",
		"-X '" + versionVar + "=v0.1.4'":              "v0.1.4",
		"-X other.Version=v9":                         "",
		"-X":                                          "",
	} {
		bi := &debug.BuildInfo{Settings: []debug.BuildSetting{{Key: "-ldflags", Value: ldflags}}}
		if got := ldflagsVersion(bi); got != want {
			t.Errorf("%q: %q, want %q", ldflags, got, want)
		}
	}
}

// TestVersionVar: versionVar names package version's Version.
func TestVersionVar(t *testing.T) {
	if want := reflect.TypeFor[version.Semver]().PkgPath() + ".Version"; versionVar != want {
		t.Errorf("versionVar %q, want %q", versionVar, want)
	}
}

func TestCompanionPath(t *testing.T) {
	t.Setenv(ContainerBinVar, "")
	root := t.TempDir()
	bin := filepath.Join(root, "local", "bin", "atl")
	if err := os.MkdirAll(filepath.Dir(bin), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bin, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	// A link on PATH to the installed atl: the companion is the install's.
	link := filepath.Join(root, "usr", "bin", "atl")
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(bin, link); err != nil {
		t.Fatal(err)
	}
	real, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(real, "local", "lib", "atl", "atl-linux-arm64")
	for _, p := range []string{bin, link} {
		if got := CompanionPath(p, "arm64"); got != want {
			t.Errorf("%s: %s, want %s", p, got, want)
		}
	}
	if got := CompanionPath("/nowhere/bin/atl", "amd64"); got != "/nowhere/lib/atl/atl-linux-amd64" {
		t.Errorf("unresolvable: %s", got)
	}
	// The variable names another for atl to run; the installed one stays
	// where it is.
	t.Setenv(ContainerBinVar, "/opt/atl-linux")
	if got := CompanionPath(bin, "arm64"); got != "/opt/atl-linux" {
		t.Errorf("$%s: %s", ContainerBinVar, got)
	}
	if got := InstalledCompanionPath(link, "arm64"); got != want {
		t.Errorf("$%s: installed at %s, want %s", ContainerBinVar, got, want)
	}
}

// TestContainerBin: on Linux task containers get atl itself, elsewhere its
// companion; the refusal says how to get one either way, and for one
// $ATL_CONTAINER_BIN names, not by an update.
func TestContainerBin(t *testing.T) {
	t.Setenv(ContainerBinVar, "")
	defer func(c bool) { Companion = c }(Companion)
	reason := errors.New("/x/atl is not a Linux (ELF) binary")

	Companion = false
	if got := ContainerBin("/x/bin/atl"); got != "/x/bin/atl" {
		t.Errorf("Linux: %s", got)
	}
	if got, want := ContainerBinError(reason, "/x/bin/atl").Error(), StaticBinError(reason).Error(); got != want {
		t.Errorf("Linux refusal %q, want %q", got, want)
	}

	Companion = true
	if got, want := ContainerBin("/x/bin/atl"), "/x/lib/atl/atl-linux-"+runtime.GOARCH; got != want {
		t.Errorf("macOS: %s, want %s", got, want)
	}
	msg := ContainerBinError(reason, "/x/lib/atl/atl-linux-arm64").Error()
	for _, want := range []string{
		"companion /x/lib/atl/atl-linux-arm64", reason.Error(), "`atl update --force`",
		"`CGO_ENABLED=0 GOOS=linux GOARCH=" + runtime.GOARCH + " go build -buildmode=exe -o /x/lib/atl/atl-linux-arm64 ./cmd/atl`",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("macOS refusal %q lacks %q", msg, want)
		}
	}
	if strings.Contains(msg, "\n") {
		t.Errorf("macOS refusal %q is not one line", msg)
	}

	// $ATL_CONTAINER_BIN's: no installer or update replaces it.
	t.Setenv(ContainerBinVar, "/src/atl-linux")
	msg = ContainerBinError(reason, "/src/atl-linux").Error()
	for _, want := range []string{"companion /src/atl-linux ($ATL_CONTAINER_BIN)", reason.Error(), "-o /src/atl-linux ./cmd/atl", "unset ATL_CONTAINER_BIN"} {
		if !strings.Contains(msg, want) {
			t.Errorf("$ATL_CONTAINER_BIN's refusal %q lacks %q", msg, want)
		}
	}
	if strings.Contains(msg, "atl update") {
		t.Errorf("$ATL_CONTAINER_BIN's refusal %q suggests atl update, which leaves it alone", msg)
	}
}
