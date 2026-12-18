package e2e

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// installStubs fake the network and the host for site/install.sh: curl
// serves files from $FIXTURES (or fails to resolve the host when
// $CURL_FAIL is set), openssl is $OPENSSL_VERSION (default version 3) and
// verifies any signature, uname says $UNAME_S/$UNAME_M (default
// Linux/x86_64), and sysctl says $PROC_TRANSLATED for whether the shell
// runs under Rosetta (no such key if unset, as on Linux). sha256sum (or
// shasum), sed and install are the real ones.
var installStubs = map[string]string{
	"curl": `#!/bin/sh
out= url=
while [ $# -gt 0 ]; do
	case $1 in
		-o) out=$2; shift ;;
		-w) shift ;;
		-*) ;;
		*) url=$1 ;;
	esac
	shift
done
if [ -n "${CURL_FAIL:-}" ]; then
	echo "curl: (6) Could not resolve host: github.com" >&2
	exit 6
fi
case $url in
	*/releases/latest) printf '%s' "https://github.com/andreujuanc/atelier/releases/tag/v9.9.9"; exit 0 ;;
esac
cp "$FIXTURES/${url##*/}" "$out" 2>/dev/null || { echo "curl: (22) 404: $url" >&2; exit 22; }
`,
	"openssl": `#!/bin/sh
case $1 in
	version) echo "${OPENSSL_VERSION:-OpenSSL 3.0.13 30 Jan 2024}" ;;
	pkeyutl) echo "Signature Verified Successfully" ;;
	*) exit 1 ;;
esac
`,
	"uname": `#!/bin/sh
case $1 in
	-s) echo "${UNAME_S:-Linux}" ;;
	-m) echo "${UNAME_M:-x86_64}" ;;
esac
`,
	"sysctl": `#!/bin/sh
[ "$*" = "-n sysctl.proc_translated" ] && [ -n "${PROC_TRANSLATED:-}" ] || { echo "sysctl: unknown oid" >&2; exit 1; }
echo "$PROC_TRANSLATED"
`,
}

// installRun is how runInstall runs site/install.sh.
type installRun struct {
	fixtures map[string]string
	env      []string
	dir      string // ATL_INSTALL_DIR under the temp home; "" → bin
	// shasumOnly: no sha256sum on PATH (as on macOS), only shasum.
	shasumOnly bool
	prepare    func(home string) // if set, run on the temp home first
}

// runInstall runs site/install.sh with installStubs first on PATH, the
// release files from fixtures, and the latest release resolved through curl.
// It returns the script's combined output, the install dir and its error.
func runInstall(t *testing.T, fixtures map[string]string, env ...string) (out, dir string, err error) {
	t.Helper()
	out, home, err := runInstallWith(t, installRun{fixtures: fixtures, env: env})
	return out, filepath.Join(home, "bin"), err
}

// runInstallWith is runInstall as r says, returning the temp home.
func runInstallWith(t *testing.T, r installRun) (out, home string, err error) {
	t.Helper()
	hasher := "sha256sum"
	if r.shasumOnly {
		hasher = "shasum"
	}
	if _, err := exec.LookPath(hasher); err != nil {
		t.Skip(hasher + " not installed")
	}
	// Read the script here so that Go's test cache tracks its contents.
	script, err := os.ReadFile("../site/install.sh")
	if err != nil {
		t.Fatal(err)
	}
	stubs, files, home := t.TempDir(), t.TempDir(), t.TempDir()
	for name, body := range installStubs {
		if err := os.WriteFile(filepath.Join(stubs, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for name, body := range r.fixtures {
		if err := os.WriteFile(filepath.Join(files, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	path := stubs + ":" + os.Getenv("PATH")
	if r.shasumOnly {
		// Only what the script and the stubs run, without sha256sum.
		tools := t.TempDir()
		for _, tool := range []string{"cat", "cp", "install", "mkdir", "mktemp", "rm", "sed", "shasum"} {
			p, err := exec.LookPath(tool)
			if err != nil {
				t.Skip(tool + " not installed")
			}
			if err := os.Symlink(p, filepath.Join(tools, tool)); err != nil {
				t.Fatal(err)
			}
		}
		path = stubs + ":" + tools
	}
	if r.prepare != nil {
		r.prepare(home)
	}
	dir := r.dir
	if dir == "" {
		dir = "bin"
	}
	cmd := exec.Command("sh", "-c", string(script), "install.sh")
	cmd.Dir = home
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "ATL_VERSION=") && !strings.HasPrefix(kv, "CURL_FAIL=") && !strings.HasPrefix(kv, "ATL_CONTAINER_BIN=") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	cmd.Env = append(cmd.Env, "PATH="+path, "HOME="+home,
		"ATL_INSTALL_DIR="+filepath.Join(home, dir), "FIXTURES="+files)
	cmd.Env = append(cmd.Env, r.env...)
	b, err := cmd.CombinedOutput()
	return string(b), home, err
}

// release returns the files of a release whose SHA256SUMS lists bin with
// sep (two spaces for sha256sum's text form, " *" for its binary form)
// between the binary's hash and its name.
func release(sep, listed string) map[string]string {
	const bin = "#!/bin/sh\necho atl v9.9.9\n"
	sum := sha256.Sum256([]byte(bin))
	return map[string]string{
		"atl-linux-amd64": bin,
		"SHA256SUMS":      hex.EncodeToString(sum[:]) + sep + listed + "\n",
		"SHA256SUMS.sig":  "sig",
		"release-key.pub": "key",
	}
}

// macRelease returns the files of a release with atl-darwin-arm64 and
// atl-linux-arm64, both listed in SHA256SUMS.
func macRelease() map[string]string {
	files := map[string]string{
		"atl-darwin-arm64": "#!/bin/sh\necho atl v9.9.9\n",
		"atl-linux-arm64":  "linux companion\n",
		"SHA256SUMS.sig":   "sig",
		"release-key.pub":  "key",
	}
	for _, name := range []string{"atl-darwin-arm64", "atl-linux-arm64"} {
		sum := sha256.Sum256([]byte(files[name]))
		files["SHA256SUMS"] += hex.EncodeToString(sum[:]) + "  " + name + "\n"
	}
	return files
}

// TestInstallScriptChecksumForms: install.sh installs the latest release
// whether SHA256SUMS lists the binary in sha256sum's text form
// ("<hash>  name") or its binary form ("<hash> *name"), as sha256sum -c and
// atl update do, and refuses a SHA256SUMS that does not list it, or lists
// another checksum.
func TestInstallScriptChecksumForms(t *testing.T) {
	for _, sep := range []string{"  ", " *"} {
		out, dir, err := runInstall(t, release(sep, "atl-linux-amd64"))
		if err != nil {
			t.Fatalf("SHA256SUMS separator %q: install.sh: %v\n%s", sep, err, out)
		}
		if !strings.Contains(out, "release v9.9.9, linux/amd64") || !strings.Contains(out, "atl-linux-amd64: OK") {
			t.Errorf("SHA256SUMS separator %q: output:\n%s", sep, out)
		}
		if _, err := os.Stat(filepath.Join(dir, "atl")); err != nil {
			t.Errorf("SHA256SUMS separator %q: %v", sep, err)
		}
	}

	out, dir, err := runInstall(t, release("  ", "atl-linux-arm64"))
	if err == nil || !strings.Contains(out, "atl-linux-amd64 is not listed in SHA256SUMS") {
		t.Errorf("SHA256SUMS without the binary: err %v, output:\n%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(dir, "atl")); !os.IsNotExist(err) {
		t.Errorf("SHA256SUMS without the binary: installed anyway (%v)", err)
	}

	files := release("  ", "atl-linux-amd64")
	files["atl-linux-amd64"] += "tampered\n"
	out, dir, err = runInstall(t, files)
	if err == nil || !strings.Contains(out, "checksum verification FAILED for atl-linux-amd64") {
		t.Errorf("another checksum: err %v, output:\n%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(dir, "atl")); !os.IsNotExist(err) {
		t.Errorf("another checksum: installed anyway (%v)", err)
	}
}

// TestInstallScriptLatestFails: when curl cannot resolve the latest release,
// install.sh fails on curl's own status (sh has no pipefail, so a pipe
// after curl would hide it) and installs nothing.
func TestInstallScriptLatestFails(t *testing.T) {
	out, dir, err := runInstall(t, release("  ", "atl-linux-amd64"), "CURL_FAIL=1")
	if err == nil || !strings.Contains(out, "atl install: error: could not resolve the latest release\n") {
		t.Errorf("err %v, output:\n%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(dir, "atl")); !os.IsNotExist(err) {
		t.Errorf("installed anyway (%v)", err)
	}
}

// macEnv makes the stubs an Apple Silicon Mac.
var macEnv = []string{"UNAME_S=Darwin", "UNAME_M=arm64"}

// TestInstallScriptMac: on an Apple Silicon Mac install.sh installs
// atl-darwin-arm64 as atl and atl-linux-arm64 as its companion in lib/atl
// beside the install dir as atl resolves it (through a link to the dir's
// parent: beside its target), with shasum where there is no sha256sum.
// With $ATL_CONTAINER_BIN set, which atl then runs instead, it says so.
func TestInstallScriptMac(t *testing.T) {
	for _, c := range []struct {
		name         string
		shasumOnly   bool
		link         bool
		containerBin string
	}{{"sha256sum", false, false, ""}, {"shasum", true, false, ""}, {"linked install dir", false, true, ""}, {"ATL_CONTAINER_BIN", false, false, "/src/atl-linux"}} {
		t.Run(c.name, func(t *testing.T) {
			r := installRun{fixtures: macRelease(), env: macEnv, shasumOnly: c.shasumOnly}
			if c.containerBin != "" {
				r.env = append(slices.Clone(macEnv), "ATL_CONTAINER_BIN="+c.containerBin)
			}
			if c.link {
				r.dir = "link/bin"
				r.prepare = func(home string) {
					if err := os.Mkdir(filepath.Join(home, "real"), 0o755); err != nil {
						t.Fatal(err)
					}
					if err := os.Symlink("real", filepath.Join(home, "link")); err != nil {
						t.Fatal(err)
					}
				}
			}
			out, home, err := runInstallWith(t, r)
			if err != nil {
				t.Fatalf("install.sh: %v\n%s", err, out)
			}
			for _, want := range []string{"release v9.9.9, darwin/arm64", "atl-darwin-arm64: OK", "atl-linux-arm64: OK", "atl v9.9.9"} {
				if !strings.Contains(out, want) {
					t.Errorf("output lacks %q:\n%s", want, out)
				}
			}
			if note := "task containers run /src/atl-linux, not"; strings.Contains(out, note) != (c.containerBin != "") {
				t.Errorf("ATL_CONTAINER_BIN %q, the note %q in the output:\n%s", c.containerBin, note, out)
			}
			root := home
			if c.link {
				root = filepath.Join(home, "real")
			}
			for path, want := range map[string]string{
				filepath.Join(root, "bin", "atl"):                    macRelease()["atl-darwin-arm64"],
				filepath.Join(root, "lib", "atl", "atl-linux-arm64"): macRelease()["atl-linux-arm64"],
			} {
				got, err := os.ReadFile(path)
				if err != nil || string(got) != want {
					t.Errorf("%s: %q, %v", path, got, err)
				}
				if fi, err := os.Lstat(path); err == nil && fi.Mode() != 0o755 {
					t.Errorf("%s: mode %v", path, fi.Mode())
				}
			}
		})
	}
}

// TestInstallScriptMacRefuses: on a Mac install.sh installs nothing, with
// one line that says why, for an Intel Mac (but a shell under Rosetta on
// Apple Silicon is fine), a LibreSSL openssl and no OpenSSL 3 where
// Homebrew puts it, and a companion SHA256SUMS does not list, or lists
// with another checksum.
func TestInstallScriptMacRefuses(t *testing.T) {
	for _, o := range []string{"/opt/homebrew/opt/openssl@3/bin/openssl", "/usr/local/opt/openssl@3/bin/openssl"} {
		if _, err := os.Stat(o); err == nil {
			t.Skip("Homebrew's OpenSSL 3 is installed: install.sh would use it")
		}
	}
	unlisted := macRelease()
	unlisted["SHA256SUMS"] = strings.Join(strings.Split(unlisted["SHA256SUMS"], "\n")[:1], "\n") + "\n"
	tampered := macRelease()
	tampered["atl-linux-arm64"] += "tampered\n"
	for _, c := range []struct {
		name  string
		files map[string]string
		env   []string
		want  string
	}{
		{"Intel", macRelease(), []string{"UNAME_S=Darwin", "UNAME_M=x86_64"}, "atl runs on macOS on Apple Silicon only (this Mac is x86_64)"},
		{"LibreSSL", macRelease(), append(macEnv[:len(macEnv):len(macEnv)], "OPENSSL_VERSION=LibreSSL 3.3.6"), "openssl >= 3 is required to verify the release signature (found: LibreSSL 3.3.6; macOS's own is LibreSSL): brew install openssl@3"},
		{"companion not listed", unlisted, macEnv, "atl-linux-arm64 is not listed in SHA256SUMS; nothing installed"},
		{"companion tampered", tampered, macEnv, "checksum verification FAILED for atl-linux-arm64; nothing installed"},
		{"another OS", macRelease(), []string{"UNAME_S=FreeBSD"}, "atl runs on Linux and macOS only (this is FreeBSD)"},
	} {
		t.Run(c.name, func(t *testing.T) {
			out, home, err := runInstallWith(t, installRun{fixtures: c.files, env: c.env})
			if err == nil || !strings.Contains(out, "atl install: error: "+c.want+"\n") {
				t.Errorf("err %v, output:\n%s", err, out)
			}
			for _, f := range []string{"bin/atl", "lib/atl/atl-linux-arm64"} {
				if _, err := os.Stat(filepath.Join(home, f)); !os.IsNotExist(err) {
					t.Errorf("%s installed anyway (%v)", f, err)
				}
			}
		})
	}

	// Rosetta: x86_64 on Apple Silicon installs the arm64 build.
	out, home, err := runInstallWith(t, installRun{fixtures: macRelease(), env: []string{"UNAME_S=Darwin", "UNAME_M=x86_64", "PROC_TRANSLATED=1"}})
	if err != nil || !strings.Contains(out, "darwin/arm64") {
		t.Errorf("under Rosetta: %v\n%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(home, "lib", "atl", "atl-linux-arm64")); err != nil {
		t.Errorf("under Rosetta: %v", err)
	}
}
