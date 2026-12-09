package e2e

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// installStubs fake the network and the host for site/install.sh: curl
// serves files from $FIXTURES (or fails to resolve the host when
// $CURL_FAIL is set), openssl is version 3 and verifies any signature, and
// uname says linux/amd64. sha256sum, grep and install are the real ones.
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
	version) echo "OpenSSL 3.0.13 30 Jan 2024" ;;
	pkeyutl) echo "Signature Verified Successfully" ;;
	*) exit 1 ;;
esac
`,
	"uname": `#!/bin/sh
case $1 in
	-s) echo Linux ;;
	-m) echo x86_64 ;;
esac
`,
}

// runInstall runs site/install.sh with installStubs first on PATH, the
// release files from fixtures, and the latest release resolved through curl.
// It returns the script's combined output, the install dir and its error.
func runInstall(t *testing.T, fixtures map[string]string, env ...string) (out, dir string, err error) {
	t.Helper()
	if _, err := exec.LookPath("sha256sum"); err != nil {
		t.Skip("sha256sum not installed")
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
	for name, body := range fixtures {
		if err := os.WriteFile(filepath.Join(files, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	dir = filepath.Join(home, "bin")
	cmd := exec.Command("sh", "-c", string(script), "install.sh")
	cmd.Dir = home
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "ATL_VERSION=") && !strings.HasPrefix(kv, "CURL_FAIL=") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	cmd.Env = append(cmd.Env, "PATH="+stubs+":"+os.Getenv("PATH"), "HOME="+home,
		"ATL_INSTALL_DIR="+dir, "FIXTURES="+files)
	cmd.Env = append(cmd.Env, env...)
	b, err := cmd.CombinedOutput()
	return string(b), dir, err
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

// TestInstallScriptChecksumForms: install.sh installs the latest release
// whether SHA256SUMS lists the binary in sha256sum's text form
// ("<hash>  name") or its binary form ("<hash> *name"), as sha256sum -c and
// atl update do, and refuses a SHA256SUMS that does not list it.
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
