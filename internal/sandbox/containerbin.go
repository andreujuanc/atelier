package sandbox

import (
	"debug/buildinfo"
	"debug/elf"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
)

// ContainerBinVar names, on a host that is not Linux, atl's companion
// (CompanionPath) in place of the one installed next to atl.
const ContainerBinVar = "ATL_CONTAINER_BIN"

// Companion reports whether task containers get a binary of their own.
// They run a static Linux atl: on a Linux host atl itself, on any other
// (macOS) its companion, the same build of atl for Linux (CompanionPath).
var Companion = runtime.GOOS != "linux"

// CompanionName is the file name of the companion for GOARCH arch, which
// is also its release asset's.
func CompanionName(arch string) string { return "atl-linux-" + arch }

// CompanionPath is where the companion of the host atl hostBin is:
// $ATL_CONTAINER_BIN, else InstalledCompanionPath.
func CompanionPath(hostBin, arch string) string {
	if p := os.Getenv(ContainerBinVar); p != "" {
		return p
	}
	return InstalledCompanionPath(hostBin, arch)
}

// InstalledCompanionPath is where the installer and atl update put the
// companion of the host atl hostBin, whatever $ATL_CONTAINER_BIN says:
// lib/atl/<CompanionName> beside the directory of hostBin with its
// symlinks resolved (~/.local/bin/atl: ~/.local/lib/atl/atl-linux-arm64):
// the FHS's place for a program's own executables, which keeps a binary
// the Mac cannot run off PATH. A hostBin whose symlinks cannot be
// resolved is taken as it is: the check of the companion then says what
// is missing.
func InstalledCompanionPath(hostBin, arch string) string {
	if real, err := filepath.EvalSymlinks(hostBin); err == nil {
		hostBin = real
	}
	return filepath.Join(filepath.Dir(filepath.Dir(hostBin)), "lib", "atl", CompanionName(arch))
}

// ContainerBin is the atl binary task and assistant containers get
// (InstallBin) for the host atl hostBin: hostBin itself on Linux, else its
// companion for GOARCH (Docker Desktop runs Linux in a VM of the Mac's
// own architecture).
func ContainerBin(hostBin string) string {
	if !Companion {
		return hostBin
	}
	return CompanionPath(hostBin, runtime.GOARCH)
}

// CheckCompanion returns nil if bin can be the companion of the host atl
// hostBin: a static Linux binary (CheckStaticBin) for arch, the Docker
// daemon's ("" → GOARCH), and the same build as hostBin (SameBuild), as
// the two talk to each other through the gate. It runs neither: a Mac
// cannot run a Linux binary.
func CheckCompanion(bin, hostBin, arch string) error {
	if err := CheckStaticBin(bin); err != nil {
		return err
	}
	if arch == "" {
		arch = runtime.GOARCH
	}
	got, err := elfArch(bin)
	if err != nil {
		return err
	}
	if got != arch {
		return fmt.Errorf("%s is built for linux/%s, but the Docker daemon runs linux/%s", bin, got, arch)
	}
	return SameBuild(hostBin, bin)
}

// elfArch is the GOARCH of the ELF binary path (its machine's name for
// one Go does not build atl for).
func elfArch(path string) (string, error) {
	f, err := elf.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	switch f.Machine {
	case elf.EM_X86_64:
		return "amd64", nil
	case elf.EM_AARCH64:
		return "arm64", nil
	}
	return f.Machine.String(), nil
}

// ContainerBinError is the error of a check of bin, the atl binary task
// containers get, as one line for the user: why they cannot run it, and
// how to get one they can. One $ATL_CONTAINER_BIN names is the user's own,
// which neither the installer nor atl update replaces.
func ContainerBinError(err error, bin string) error {
	if !Companion {
		return StaticBinError(err)
	}
	build := fmt.Sprintf("`CGO_ENABLED=0 GOOS=linux GOARCH=%s go build -buildmode=exe -o %s ./cmd/atl`", runtime.GOARCH, bin)
	if os.Getenv(ContainerBinVar) != "" {
		return fmt.Errorf("task containers run atl's Linux companion %s ($%s), a static Linux build of this same atl: %v; "+
			"build it from atl's checkout: %s, or unset %s to run the one installed with atl",
			bin, ContainerBinVar, err, build, ContainerBinVar)
	}
	return fmt.Errorf("task containers run atl's Linux companion %s, a static Linux build of this same atl: %v; "+
		"reinstall atl, or run `atl update --force`, or build both from one checkout: %s",
		bin, err, build)
}

// versionVar is what a release build sets with -X (package version).
const versionVar = "github.com/andreujuanc/atelier/internal/version.Version"

// SameBuild returns nil if the binaries a and b, which may be built for
// different platforms, are the same build of atl, as their build info
// (debug/buildinfo) records it: Go's version, the main module's (Go
// derives it from the VCS), the VCS revision and whether the tree had
// changes (both when Go stamps them: in a git checkout, not a worktree,
// as releases are built), the version -ldflags set (recorded only without
// -trimpath, which releases build with), and the version of each module
// both link (one platform may need a module the other does not). Two
// builds of one revision with changes in the tree are not told apart.
func SameBuild(a, b string) error {
	ai, err := buildinfo.ReadFile(a)
	if err != nil {
		return fmt.Errorf("%s: no Go build info: %w", a, err)
	}
	bi, err := buildinfo.ReadFile(b)
	if err != nil {
		return fmt.Errorf("%s: no Go build info: %w", b, err)
	}
	return sameBuild(a, b, ai, bi)
}

func sameBuild(a, b string, ai, bi *debug.BuildInfo) error {
	af, bf := buildFields(ai), buildFields(bi)
	for _, k := range buildKeys(af, bf) {
		if af[k] != bf[k] {
			return fmt.Errorf("%s is not the same build as %s (%s %s, not %s)", b, a, k, orNone(bf[k]), orNone(af[k]))
		}
	}
	return nil
}

// buildFields is what tells builds of atl apart in bi, by name: those of
// the main module (in buildKeys' order), and "module <path>" of each
// other module.
func buildFields(bi *debug.BuildInfo) map[string]string {
	f := map[string]string{
		"Go":            bi.GoVersion,
		"atl module":    bi.Main.Version,
		"version":       ldflagsVersion(bi),
		"revision":      setting(bi, "vcs.revision"),
		"modified tree": setting(bi, "vcs.modified"),
	}
	for _, d := range bi.Deps {
		v := d.Version
		if d.Replace != nil {
			v += " => " + d.Replace.Path + " " + d.Replace.Version
		}
		f["module "+d.Path] = v
	}
	return f
}

// buildKeys is the names of a and b in the order they are compared: the
// main module's, then, sorted, the other modules both have.
func buildKeys(a, b map[string]string) []string {
	keys := []string{"Go", "atl module", "version", "revision", "modified tree"}
	var mods []string
	for k := range a {
		if _, ok := b[k]; ok && strings.HasPrefix(k, "module ") {
			mods = append(mods, k)
		}
	}
	slices.Sort(mods)
	return append(keys, mods...)
}

func setting(bi *debug.BuildInfo, key string) string {
	for _, s := range bi.Settings {
		if s.Key == key {
			return s.Value
		}
	}
	return ""
}

// ldflagsVersion is the version the build's recorded -ldflags set with
// -X (as `-X name=value` or `-X=name=value`), "" if none.
func ldflagsVersion(bi *debug.BuildInfo) string {
	fields := strings.Fields(setting(bi, "-ldflags"))
	for i, f := range fields {
		x, ok := strings.CutPrefix(f, "-X=")
		if !ok && (f == "-X" || f == "--X") && i+1 < len(fields) {
			x, ok = fields[i+1], true
		}
		if !ok {
			continue
		}
		if v, ok := strings.CutPrefix(strings.Trim(x, `'"`), versionVar+"="); ok {
			return v
		}
	}
	return ""
}

func orNone(s string) string {
	if s == "" {
		return "none"
	}
	return s
}
