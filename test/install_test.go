package e2e

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/andreujuanc/atelier/internal/update"
)

// installStubs fake the network and the host for site/install.sh: curl
// serves files from $FIXTURES (or fails to resolve the host when
// $CURL_FAIL is set), openssl is $OPENSSL_VERSION (default version 3) and
// verifies any signature, uname says $UNAME_S/$UNAME_M (default
// Linux/x86_64), and sysctl says $PROC_TRANSLATED for whether the shell
// runs under Rosetta (no such key if unset, as on Linux). xcode-select -p
// says $XCODE_DEVELOPER_DIR, where the Command Line Tools are (none if
// unset), and xcrun finds their swift, which checks that install.sh hands
// it a CryptoKit script and the release's files and exits $SWIFT_EXIT
// (default 0, verified); without the tools, xcrun leaves $HOME/xcrun-dialog
// for the install dialog macOS's would pop up. sha256sum (or shasum), sed
// and install are the real ones.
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
	"xcode-select": `#!/bin/sh
[ "$*" = -p ] && [ -n "${XCODE_DEVELOPER_DIR:-}" ] || { echo "xcode-select: error: unable to get active developer directory" >&2; exit 2; }
echo "$XCODE_DEVELOPER_DIR"
`,
	"xcrun": `#!/bin/sh
[ -d "${XCODE_DEVELOPER_DIR:-/nonexistent}" ] || { touch "$HOME/xcrun-dialog"; echo "xcrun: error: invalid active developer path" >&2; exit 1; }
case $1 in
	--find) [ "$2" = swift ] && echo "$XCODE_DEVELOPER_DIR/usr/bin/swift" ;;
	swift)
		{ printf 'atelier release v9.9.9\n'; cat "$FIXTURES/SHA256SUMS"; } >"$HOME/want-signed"
		grep -qx 'import CryptoKit' "$2" && [ "$3 $4 $5" = "release-key.pub signed SHA256SUMS.sig" ] &&
			cmp -s "$4" "$HOME/want-signed" && cmp -s "$3" "$FIXTURES/release-key.pub" && cmp -s "$5" "$FIXTURES/SHA256SUMS.sig" ||
			{ echo "swift: unexpected: $*" >&2; exit 1; }
		[ "${SWIFT_EXIT:-0}" = 0 ] || echo "swift: exit $SWIFT_EXIT" >&2
		exit "${SWIFT_EXIT:-0}" ;;
	*) exit 1 ;;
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
// Homebrew puts it, without the Command Line Tools (not even asking xcrun,
// which would offer to install them) or with their swift failing to check
// the signature, and a companion SHA256SUMS does not list, or lists with
// another checksum.
func TestInstallScriptMacRefuses(t *testing.T) {
	skipHomebrewOpenSSL(t)
	libre := append(slices.Clone(macEnv), "OPENSSL_VERSION=LibreSSL 3.3.6")
	clt := append(slices.Clone(libre), "XCODE_DEVELOPER_DIR="+t.TempDir())
	const noVerifier = "openssl >= 3 or the Xcode Command Line Tools are required to verify the release signature (found: openssl LibreSSL 3.3.6, no Command Line Tools; macOS's own openssl is LibreSSL): brew install openssl@3, or xcode-select --install"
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
		{"LibreSSL", macRelease(), libre, noVerifier},
		{"LibreSSL, Command Line Tools removed", macRelease(), append(slices.Clone(libre), "XCODE_DEVELOPER_DIR=/nonexistent/CommandLineTools"), noVerifier},
		{"swift: bad signature", macRelease(), append(slices.Clone(clt), "SWIFT_EXIT=10"), "signature verification FAILED for SHA256SUMS of v9.9.9; nothing installed"},
		{"swift: bad key", macRelease(), append(slices.Clone(clt), "SWIFT_EXIT=11"), "signature verification FAILED for SHA256SUMS of v9.9.9; nothing installed"},
		{"swift fails", macRelease(), append(slices.Clone(clt), "SWIFT_EXIT=1"), "swift could not check the signature (exit status 1); nothing installed (or verify with OpenSSL 3: brew install openssl@3)"},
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
			if _, err := os.Stat(filepath.Join(home, "xcrun-dialog")); err == nil {
				t.Error("install.sh ran xcrun without the Command Line Tools: macOS would offer to install them")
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

// skipHomebrewOpenSSL skips t where Homebrew's OpenSSL 3 is installed:
// install.sh would find it there, whatever the stubs say.
func skipHomebrewOpenSSL(t *testing.T) {
	t.Helper()
	for _, o := range []string{"/opt/homebrew/opt/openssl@3/bin/openssl", "/usr/local/opt/openssl@3/bin/openssl"} {
		if _, err := os.Stat(o); err == nil {
			t.Skip("Homebrew's OpenSSL 3 is installed: install.sh would use it")
		}
	}
}

// TestInstallScriptMacSwift: on a Mac without OpenSSL 3, install.sh checks
// the signature with the Command Line Tools' swift (CryptoKit) and installs;
// with OpenSSL 3 it uses openssl, as it does on Linux, swift or not, where
// an older openssl is refused.
func TestInstallScriptMacSwift(t *testing.T) {
	skipHomebrewOpenSSL(t)
	clt := "XCODE_DEVELOPER_DIR=" + t.TempDir()
	const viaSwift, viaOpenSSL = "  signature: Signature Verified Successfully (swift, CryptoKit)\n", "  signature: Signature Verified Successfully\n"

	out, home, err := runInstallWith(t, installRun{fixtures: macRelease(), env: append(slices.Clone(macEnv), "OPENSSL_VERSION=LibreSSL 3.3.6", clt)})
	if err != nil || !strings.Contains(out, viaSwift) || !strings.Contains(out, "atl-linux-arm64: OK") {
		t.Fatalf("LibreSSL and swift: %v\n%s", err, out)
	}
	for _, f := range []string{"bin/atl", "lib/atl/atl-linux-arm64"} {
		if _, err := os.Stat(filepath.Join(home, f)); err != nil {
			t.Errorf("LibreSSL and swift: %v", err)
		}
	}

	out, _, err = runInstallWith(t, installRun{fixtures: macRelease(), env: append(slices.Clone(macEnv), clt, "SWIFT_EXIT=10")})
	if err != nil || !strings.Contains(out, viaOpenSSL) {
		t.Errorf("OpenSSL 3 and swift: %v\n%s", err, out)
	}

	out, _, err = runInstallWith(t, installRun{fixtures: release("  ", "atl-linux-amd64"), env: []string{clt, "OPENSSL_VERSION=OpenSSL 1.1.1w  11 Sep 2023"}})
	if err == nil || !strings.Contains(out, "atl install: error: openssl >= 3 is required to verify the release signature (found: OpenSSL 1.1.1w  11 Sep 2023)\n") {
		t.Errorf("Linux, OpenSSL 1.1 and swift: %v\n%s", err, out)
	}
}

// TestInstallSwiftVerifier runs the CryptoKit check install.sh writes for a
// Mac without OpenSSL 3 (macos.yml runs it; it needs the Command Line
// Tools): it accepts a signature of update.SignedMessage by any Ed25519 key
// of the PEM file, other blocks ignored, as atl update does, and refuses
// anything else, by exit status (10: no key signed it; 11: unfit files).
func TestInstallSwiftVerifier(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("CryptoKit is macOS's")
	}
	if err := exec.Command("xcode-select", "-p").Run(); err != nil {
		t.Skip("no Command Line Tools")
	}
	script, err := os.ReadFile("../site/install.sh")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?s)<<-'SWIFT'\n(.*?)\n\tSWIFT\n`).FindSubmatch(script)
	if m == nil {
		t.Fatal("install.sh has no verify.swift heredoc")
	}
	dir := t.TempDir()
	write := func(name string, b []byte) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, b, 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	swift := write("verify.swift", regexp.MustCompile(`(?m)^\t+`).ReplaceAll(append(m[1], '\n'), nil))

	pub := func() (string, ed25519.PrivateKey) {
		k, priv, err := ed25519.GenerateKey(nil)
		if err != nil {
			t.Fatal(err)
		}
		der, err := x509.MarshalPKIXPublicKey(k)
		if err != nil {
			t.Fatal(err)
		}
		return string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})), priv
	}
	k1, priv1 := pub()
	k2, priv2 := pub()
	ec, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ecDER, err := x509.MarshalPKIXPublicKey(&ec.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	ecPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: ecDER}))
	other := "-----BEGIN CERTIFICATE-----\nAAAA\n-----END CERTIFICATE-----\n"

	sums := []byte("0123  atl-darwin-arm64\n")
	msg := write("signed", update.SignedMessage("v9.9.9", sums))
	sig1, sig2 := ed25519.Sign(priv1, update.SignedMessage("v9.9.9", sums)), ed25519.Sign(priv2, update.SignedMessage("v9.9.9", sums))
	for _, c := range []struct {
		name, keys string
		sig        []byte
		want       int
	}{
		{"key", "# the release key\n" + k1, sig1, 0},
		{"another key", k1, sig2, 10},
		{"first of two keys", k1 + k2, sig1, 0},
		{"second of two keys", k1 + k2, sig2, 0},
		{"CRLF", strings.ReplaceAll(k1+k2, "\n", "\r\n"), sig2, 0},
		{"another block", other + k1, sig1, 0},
		{"not Ed25519", ecPEM + k1, sig1, 11},
		{"no key", "# none\n", sig1, 11},
		{"short signature", k1, sig1[:63], 11},
		{"another tag", k1, ed25519.Sign(priv1, update.SignedMessage("v9.9.8", sums)), 10},
	} {
		t.Run(c.name, func(t *testing.T) {
			keys, sig := write("keys.pem", []byte(c.keys)), write("sig", c.sig)
			out, err := exec.Command("xcrun", "swift", swift, keys, msg, sig).CombinedOutput()
			got := 0
			if err != nil {
				var exit *exec.ExitError
				if !errors.As(err, &exit) {
					t.Fatal(err)
				}
				got = exit.ExitCode()
			}
			if got != c.want {
				t.Errorf("exit status %d, want %d:\n%s", got, c.want, out)
			}
			// As atl update decides it.
			parsed, err := update.ParseKeys([]byte(c.keys))
			if goOK := err == nil && update.VerifySums(parsed, "v9.9.9", sums, c.sig) == nil; goOK != (got == 0) {
				t.Errorf("verify.swift: exit status %d, but atl update says %v", got, goOK)
			}
		})
	}
}
