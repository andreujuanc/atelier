package update

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"debug/macho"
	"encoding/binary"
	"encoding/hex"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/andreujuanc/atelier/internal/sandbox"
)

func newKey(t *testing.T) ed25519.PrivateKey {
	t.Helper()
	_, k, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func pub(k ed25519.PrivateKey) ed25519.PublicKey { return k.Public().(ed25519.PublicKey) }

// fakeGitHub serves a latest release tag with assets atl-linux-arm64
// (bin), atl-darwin-arm64 (mac, if set), SHA256SUMS (sums; computed from
// bin and mac when empty) and SHA256SUMS.sig (made with key for signTag,
// default tag; sig if set).
type fakeGitHub struct {
	tag      string
	bin      []byte
	mac      []byte
	sums     string
	noAssets bool
	key      ed25519.PrivateKey
	signTag  string
	sig      []byte
	noSig    bool
	calls    atomic.Int32
}

func (f *fakeGitHub) sumsText() string {
	if f.sums != "" {
		return f.sums
	}
	h := sha256.Sum256(f.bin)
	s := hex.EncodeToString(h[:]) + "  atl-linux-amd64\n" + hex.EncodeToString(h[:]) + " *atl-linux-arm64\n"
	if f.mac != nil {
		h := sha256.Sum256(f.mac)
		s += hex.EncodeToString(h[:]) + "  atl-darwin-arm64\n"
	}
	return s
}

func (f *fakeGitHub) serve(t *testing.T) *httptest.Server {
	t.Helper()
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("User-Agent") == "" {
			http.Error(w, "no user agent", http.StatusForbidden)
			return
		}
		releases := "/" + Repo + "/releases"
		if r.URL.Path == releases+"/latest" {
			// As github.com: to the release's page, absolute.
			f.calls.Add(1)
			if f.tag == "" {
				http.Redirect(w, r, srv.URL+releases, http.StatusFound)
				return
			}
			http.Redirect(w, r, srv.URL+releases+"/tag/"+url.PathEscape(f.tag), http.StatusFound)
			return
		}
		// Assets: redirected to another path first, as to GitHub's asset host.
		if name, ok := strings.CutPrefix(r.URL.Path, releases+"/download/"+f.tag+"/"); ok && f.tag != "" && !f.noAssets {
			http.Redirect(w, r, "/assets/"+name, http.StatusFound)
			return
		}
		switch r.URL.Path {
		case "/assets/atl-linux-arm64":
			w.Write(f.bin)
		case "/assets/atl-darwin-arm64":
			if f.mac == nil {
				http.NotFound(w, r)
				return
			}
			w.Write(f.mac)
		case "/assets/SHA256SUMS":
			fmt.Fprint(w, f.sumsText())
		case "/assets/SHA256SUMS.sig":
			if f.noSig {
				http.NotFound(w, r)
				return
			}
			if f.sig != nil {
				w.Write(f.sig)
				return
			}
			tag := f.signTag
			if tag == "" {
				tag = f.tag
			}
			w.Write(ed25519.Sign(f.key, SignedMessage(tag, []byte(f.sumsText()))))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// testUpdater talks to srv and trusts key, for linux/arm64; the binary
// "runs" by printing its contents' first line (RunVersion).
func testUpdater(t *testing.T, srv *httptest.Server, key ed25519.PrivateKey) *Updater {
	t.Helper()
	return &Updater{
		Web:            srv.URL,
		HTTP:           srv.Client(),
		OS:             "linux",
		Arch:           "arm64",
		Now:            func() time.Time { return time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC) },
		Cache:          filepath.Join(t.TempDir(), "state", "update-check.json"),
		Keys:           []ed25519.PublicKey{pub(key)},
		CheckBin:       func(string) error { return nil },
		CheckHost:      func(string, string) error { panic("CheckHost on Linux") },
		CheckCompanion: func(string, string, string) error { panic("CheckCompanion on Linux") },
		RunVersion: func(_ context.Context, path string) (string, error) {
			data, err := os.ReadFile(path)
			if err != nil {
				return "", err
			}
			line, _, _ := strings.Cut(string(data), "\n")
			return line + "\n", nil
		},
	}
}

func target(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "atl")
	if err := os.WriteFile(p, []byte("old\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestInstall(t *testing.T) {
	key := newKey(t)
	gh := &fakeGitHub{tag: "v0.1.5", bin: []byte("v0.1.5\nbinary"), key: key}
	u := testUpdater(t, gh.serve(t), key)
	rel, err := u.Latest(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	dst := target(t)
	if err := u.Install(context.Background(), rel, dst); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(dst)
	if string(got) != string(gh.bin) {
		t.Errorf("target = %q, want the release binary", got)
	}
	if fi, _ := os.Stat(dst); fi.Mode().Perm() != 0o755 {
		t.Errorf("mode %v, want 0755", fi.Mode().Perm())
	}
	assertNoTemp(t, dst)
}

// TestInstallKeepsMode: the new binary gets the permissions of the one it
// replaces, not a fixed 0755.
func TestInstallKeepsMode(t *testing.T) {
	key := newKey(t)
	gh := &fakeGitHub{tag: "v0.1.5", bin: []byte("v0.1.5\nbinary"), key: key}
	u := testUpdater(t, gh.serve(t), key)
	rel, err := u.Latest(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	dst := target(t)
	if err := os.Chmod(dst, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := u.Install(context.Background(), rel, dst); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(dst); fi.Mode().Perm() != 0o750 {
		t.Errorf("mode %v, want 0750", fi.Mode().Perm())
	}
	assertNoTemp(t, dst)
}

// TestInstallRotation: during a key rotation atl trusts both keys and
// installs a release signed with either.
func TestInstallRotation(t *testing.T) {
	oldKey, newKey := newKey(t), newKey(t)
	gh := &fakeGitHub{tag: "v0.1.5", bin: []byte("v0.1.5\n"), key: newKey}
	u := testUpdater(t, gh.serve(t), oldKey)
	u.Keys = append(u.Keys, pub(newKey))
	rel, err := u.Latest(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if err := u.Install(context.Background(), rel, target(t)); err != nil {
		t.Fatal(err)
	}
}

// TestInstallRefuses: whatever fails, the target stays as it was, no temp
// file is left, and a binary is never run unless its release is signed.
func TestInstallRefuses(t *testing.T) {
	key, other := newKey(t), newKey(t)
	for _, c := range []struct {
		name  string
		gh    *fakeGitHub
		setup func(u *Updater)
		want  string
	}{
		{"unsigned", &fakeGitHub{tag: "v0.1.5", bin: []byte("v0.1.5\n"), noSig: true}, nil, "has no SHA256SUMS.sig (it is not signed)"},
		{"other key", &fakeGitHub{tag: "v0.1.5", bin: []byte("v0.1.5\n"), key: other}, nil, "does not check out with atl's release key"},
		{"signed for another tag", &fakeGitHub{tag: "v0.1.5", bin: []byte("v0.1.4\n"), key: key, signTag: "v0.1.4"}, nil, "does not check out with atl's release key"},
		{"garbage signature", &fakeGitHub{tag: "v0.1.5", bin: []byte("v0.1.5\n"), sig: bytes.Repeat([]byte{7}, ed25519.SignatureSize)}, nil, "does not check out"},
		{"short signature", &fakeGitHub{tag: "v0.1.5", bin: []byte("v0.1.5\n"), sig: []byte("sig\n")}, nil, "not an Ed25519 signature"},
		{"no release key", &fakeGitHub{tag: "v0.1.5", bin: []byte("v0.1.5\n"), key: key}, func(u *Updater) { u.Keys = nil }, "no release key"},
		{"checksum", &fakeGitHub{tag: "v0.1.5", bin: []byte("v0.1.5\n"), key: key, sums: strings.Repeat("ab", 32) + "  atl-linux-arm64\n"}, nil, "checksum"},
		{"no checksum line", &fakeGitHub{tag: "v0.1.5", bin: []byte("v0.1.5\n"), key: key, sums: strings.Repeat("ab", 32) + "  atl-linux-amd64\n"}, nil, "no checksum for atl-linux-arm64"},
		{"no build for arch", &fakeGitHub{tag: "v0.1.5", bin: []byte("v0.1.5\n"), key: key}, func(u *Updater) { u.Arch = "riscv64" }, "no build for linux/riscv64"},
		{"no assets", &fakeGitHub{tag: "v0.1.5", noAssets: true}, nil, "has no SHA256SUMS"},
		{"not static", &fakeGitHub{tag: "v0.1.5", bin: []byte("v0.1.5\n"), key: key}, func(u *Updater) {
			u.CheckBin = func(p string) error { return fmt.Errorf("%s is dynamically linked", p) }
		}, "dynamically linked"},
		{"wrong version", &fakeGitHub{tag: "v0.1.5", bin: []byte("v0.1.4\n"), key: key}, nil, `says it is "v0.1.4"`},
	} {
		t.Run(c.name, func(t *testing.T) {
			u := testUpdater(t, c.gh.serve(t), key)
			badSig := c.gh.noSig || c.gh.sig != nil || c.gh.key == nil || !bytes.Equal(c.gh.key, key) || c.gh.signTag != ""
			if badSig {
				// Not validly signed: its binary must never run.
				u.RunVersion = func(context.Context, string) (string, error) { panic("ran a binary from an unsigned release") }
			}
			if c.setup != nil {
				c.setup(u)
			}
			rel, err := u.Latest(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			dst := target(t)
			err = u.Install(context.Background(), rel, dst)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("Install error %v, want one containing %q", err, c.want)
			}
			if got, _ := os.ReadFile(dst); string(got) != "old\n" {
				t.Errorf("target changed to %q", got)
			}
			assertNoTemp(t, dst)
		})
	}
}

func assertNoTemp(t *testing.T, dst string) {
	t.Helper()
	entries, _ := os.ReadDir(filepath.Dir(dst))
	for _, e := range entries {
		if e.Name() != filepath.Base(dst) {
			t.Errorf("left %s behind", e.Name())
		}
	}
}

func pemOf(t *testing.T, k any) string {
	t.Helper()
	der, err := x509.MarshalPKIXPublicKey(k)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))
}

func TestParseKeys(t *testing.T) {
	a, b := newKey(t), newKey(t)
	keys, err := ParseKeys([]byte("# comment\n" + pemOf(t, pub(a)) + "\nmore text\n" + pemOf(t, pub(b))))
	if err != nil || len(keys) != 2 || !keys[0].Equal(pub(a)) || !keys[1].Equal(pub(b)) {
		t.Errorf("ParseKeys = %d keys, %v", len(keys), err)
	}
	ec, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ParseKeys([]byte(pemOf(t, &ec.PublicKey))); err == nil {
		t.Error("an ECDSA key was accepted")
	}
	// The key built into atl parses.
	if _, err := ParseKeys(releaseKeyPEM); err != nil {
		t.Errorf("release-key.pub: %v", err)
	}
}

func TestLatest(t *testing.T) {
	gh := &fakeGitHub{}
	u := testUpdater(t, gh.serve(t), newKey(t))
	if _, err := u.Latest(context.Background()); err == nil || !strings.Contains(err.Error(), "no release yet") {
		t.Errorf("no release: err %v", err)
	}
	gh.tag = "nightly"
	if _, err := u.Latest(context.Background()); err == nil || !strings.Contains(err.Error(), "not a version") {
		t.Errorf("bad tag: err %v", err)
	}
}

func TestCheckCaches(t *testing.T) {
	gh := &fakeGitHub{tag: "v0.1.5"}
	u := testUpdater(t, gh.serve(t), newKey(t))
	now := u.Now()
	ctx := context.Background()
	for i, c := range []struct {
		at    time.Duration // after now
		tag   string        // GitHub's latest by then
		want  string
		calls int32
	}{
		{0, "v0.1.5", "v0.1.5", 1},
		{time.Hour, "v0.1.6", "v0.1.5", 1},                // cached
		{CheckEvery + time.Minute, "v0.1.6", "v0.1.6", 2}, // stale: asks again
		{-time.Hour, "v0.1.7", "v0.1.7", 3},               // clock went back: asks again
	} {
		gh.tag = c.tag
		u.Now = func() time.Time { return now.Add(c.at) }
		got, err := u.Check(ctx, CheckEvery)
		if err != nil {
			t.Fatal(err)
		}
		if got != c.want || gh.calls.Load() != c.calls {
			t.Errorf("%d: Check = %q after %d calls, want %q after %d", i, got, gh.calls.Load(), c.want, c.calls)
		}
	}
	assertNoTemp(t, u.Cache)
}

// TestNoBinaryForArch: SHA256SUMS lists a build the release lacks.
func TestNoBinaryForArch(t *testing.T) {
	key := newKey(t)
	gh := &fakeGitHub{tag: "v0.1.5", bin: []byte("v0.1.5\n"), key: key,
		sums: strings.Repeat("ab", 32) + "  atl-linux-riscv64\n"}
	u := testUpdater(t, gh.serve(t), key)
	u.Arch = "riscv64"
	rel, err := u.Latest(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	dst := target(t)
	if err := u.Install(context.Background(), rel, dst); err == nil || !strings.Contains(err.Error(), "has no atl-linux-riscv64 (no build for linux/riscv64)") {
		t.Errorf("Install error %v", err)
	}
	assertNoTemp(t, dst)
}

// macEnv is a Mac's install: atl in <root>/bin, its companion in
// <root>/lib/atl (none yet unless companion), and the Updater that
// installs release gh there (CheckHost and CheckCompanion pass, and say
// what they were given in checked).
func macEnv(t *testing.T, gh *fakeGitHub, key ed25519.PrivateKey, companion bool) (u *Updater, host, comp string, checked *[]string) {
	t.Helper()
	t.Setenv(sandbox.ContainerBinVar, "")
	u = testUpdater(t, gh.serve(t), key)
	u.OS = "darwin"
	u.CheckBin = func(string) error { panic("CheckBin of a Mac's atl") }
	checked = new([]string)
	u.CheckHost = func(p, arch string) error {
		*checked = append(*checked, "host "+readTest(t, p)+" "+arch)
		return nil
	}
	u.CheckCompanion = func(bin, hostBin, arch string) error {
		*checked = append(*checked, "companion "+readTest(t, bin)+" of "+readTest(t, hostBin)+" "+arch)
		return nil
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	host = filepath.Join(root, "bin", "atl")
	comp = filepath.Join(root, "lib", "atl", "atl-linux-arm64")
	files := []string{host}
	if companion {
		files = append(files, comp)
	}
	for _, f := range files {
		if err := os.MkdirAll(filepath.Dir(f), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f, []byte("old\n"), 0o750); err != nil {
			t.Fatal(err)
		}
	}
	return u, host, comp, checked
}

func readTest(t *testing.T, p string) string {
	t.Helper()
	data, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return strings.ReplaceAll(string(data), "\n", "|")
}

// TestInstallMac: on macOS Install puts the release's atl-darwin-<arch>
// in place of atl and its atl-linux-<arch> beside it as the companion,
// the host binary checked as a Mac's and run, the companion checked
// against it; the companion's directory is made when missing, and an
// existing companion keeps its permissions.
func TestInstallMac(t *testing.T) {
	key := newKey(t)
	for _, had := range []bool{false, true} {
		gh := &fakeGitHub{tag: "v0.1.5", bin: []byte("linux v0.1.5\n"), mac: []byte("v0.1.5\nmac"), key: key}
		u, host, comp, checked := macEnv(t, gh, key, had)
		rel, err := u.Latest(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if err := u.Install(context.Background(), rel, host); err != nil {
			t.Fatalf("companion there %v: %v", had, err)
		}
		if got := readTest(t, host); got != "v0.1.5|mac" {
			t.Errorf("atl = %q", got)
		}
		if got := readTest(t, comp); got != "linux v0.1.5|" {
			t.Errorf("companion = %q", got)
		}
		want := []string{"host v0.1.5|mac arm64", "companion linux v0.1.5| of v0.1.5|mac arm64"}
		if strings.Join(*checked, "; ") != strings.Join(want, "; ") {
			t.Errorf("checked %q, want %q", *checked, want)
		}
		mode := os.FileMode(0o755)
		if had {
			mode = 0o750
		}
		if fi, _ := os.Stat(comp); fi.Mode().Perm() != mode {
			t.Errorf("companion there %v: mode %v, want %v", had, fi.Mode().Perm(), mode)
		}
		assertNoTemp(t, host)
		assertNoTemp(t, comp)
	}
}

// TestInstallMacContainerBin: the companion $ATL_CONTAINER_BIN names is
// the user's: Install replaces atl and the companion installed beside it,
// which atl runs once the variable goes, and leaves the user's alone;
// ContainerBinNote says which of the two task containers run. A variable
// that names the installed one itself makes no note. On Linux, which has
// no companion, the variable names none.
func TestInstallMacContainerBin(t *testing.T) {
	key := newKey(t)
	gh := &fakeGitHub{tag: "v0.1.5", bin: []byte("linux v0.1.5\n"), mac: []byte("v0.1.5\nmac"), key: key}
	u, host, comp, checked := macEnv(t, gh, key, true)
	own := filepath.Join(t.TempDir(), "atl-linux")
	if err := os.WriteFile(own, []byte("dev\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv(sandbox.ContainerBinVar, own)
	if got := u.CompanionTarget(host); got != comp {
		t.Errorf("CompanionTarget = %q, want the installed %q", got, comp)
	}
	rel, err := u.Latest(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if err := u.Install(context.Background(), rel, host); err != nil {
		t.Fatal(err)
	}
	if got := readTest(t, host); got != "v0.1.5|mac" {
		t.Errorf("atl = %q", got)
	}
	if got := readTest(t, comp); got != "linux v0.1.5|" {
		t.Errorf("the installed companion = %q, want the release's", got)
	}
	if got := readTest(t, own); got != "dev|" {
		t.Errorf("$%s's companion = %q, want it left alone", sandbox.ContainerBinVar, got)
	}
	want := []string{"host v0.1.5|mac arm64", "companion linux v0.1.5| of v0.1.5|mac arm64"}
	if strings.Join(*checked, "; ") != strings.Join(want, "; ") {
		t.Errorf("checked %q, want %q", *checked, want)
	}
	assertNoTemp(t, host)
	assertNoTemp(t, comp)
	note := u.ContainerBinNote(host)
	for _, want := range []string{"$" + sandbox.ContainerBinVar + " is set", "task containers run " + own + ", not " + comp, "unset it"} {
		if !strings.Contains(note, want) {
			t.Errorf("note %q lacks %q", note, want)
		}
	}

	t.Setenv(sandbox.ContainerBinVar, comp)
	if note := u.ContainerBinNote(host); note != "" {
		t.Errorf("$%s naming the installed companion: note %q", sandbox.ContainerBinVar, note)
	}
	t.Setenv(sandbox.ContainerBinVar, "")
	if note := u.ContainerBinNote(host); note != "" {
		t.Errorf("$%s unset: note %q", sandbox.ContainerBinVar, note)
	}

	u.OS = "linux"
	t.Setenv(sandbox.ContainerBinVar, own)
	if got, note := u.CompanionTarget(host), u.ContainerBinNote(host); got != "" || note != "" {
		t.Errorf("on Linux, CompanionTarget = %q, note %q", got, note)
	}
}

// TestInstallMacCompanionRenameFails: atl is replaced first; when the
// companion then cannot be, the error says which is new, which is old and
// what installs both again, and no temp file is left.
func TestInstallMacCompanionRenameFails(t *testing.T) {
	key := newKey(t)
	gh := &fakeGitHub{tag: "v0.1.5", bin: []byte("linux v0.1.5\n"), mac: []byte("v0.1.5\nmac"), key: key}
	u, host, comp, _ := macEnv(t, gh, key, false)
	// A directory with something in it: no file is renamed over it.
	if err := os.MkdirAll(filepath.Join(comp, "x"), 0o755); err != nil {
		t.Fatal(err)
	}
	rel, err := u.Latest(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	err = u.Install(context.Background(), rel, host)
	for _, want := range []string{"atl v0.1.5 is installed at " + host, "its Linux companion is not", comp + " is still the old one", "atl update --force"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("Install error %v, want one containing %q", err, want)
		}
	}
	if got := readTest(t, host); got != "v0.1.5|mac" {
		t.Errorf("atl = %q, want the new one", got)
	}
	assertNoTemp(t, host)
	assertNoTemp(t, comp)
}

// TestInstallMacRefuses: whatever fails, neither atl nor its companion
// changes and no temp file is left.
func TestInstallMacRefuses(t *testing.T) {
	key := newKey(t)
	h := func(b string) string { s := sha256.Sum256([]byte(b)); return hex.EncodeToString(s[:]) }
	for _, c := range []struct {
		name  string
		gh    *fakeGitHub
		setup func(u *Updater)
		want  string
	}{
		{"no mac build", &fakeGitHub{tag: "v0.1.5", bin: []byte("linux\n"), key: key}, nil, "no checksum for atl-darwin-arm64 (no build for darwin/arm64)"},
		{"no companion", &fakeGitHub{tag: "v0.1.5", bin: []byte("linux\n"), mac: []byte("v0.1.5\n"), key: key,
			sums: h("v0.1.5\n") + "  atl-darwin-arm64\n"}, nil, "no checksum for atl-linux-arm64 (no build for linux/arm64)"},
		{"companion checksum", &fakeGitHub{tag: "v0.1.5", bin: []byte("linux\n"), mac: []byte("v0.1.5\n"), key: key,
			sums: h("v0.1.5\n") + "  atl-darwin-arm64\n" + strings.Repeat("ab", 32) + "  atl-linux-arm64\n"}, nil, "download atl-linux-arm64: checksum"},
		{"not a mac binary", &fakeGitHub{tag: "v0.1.5", bin: []byte("linux\n"), mac: []byte("v0.1.5\n"), key: key}, func(u *Updater) {
			u.CheckHost = func(p, _ string) error { return fmt.Errorf("%s is not a macOS (Mach-O) binary", p) }
		}, "is not a macOS (Mach-O) binary"},
		{"wrong version", &fakeGitHub{tag: "v0.1.5", bin: []byte("linux\n"), mac: []byte("v0.1.4\n"), key: key}, nil, `says it is "v0.1.4"`},
		{"companion of another build", &fakeGitHub{tag: "v0.1.5", bin: []byte("linux\n"), mac: []byte("v0.1.5\n"), key: key}, func(u *Updater) {
			u.CheckCompanion = func(bin, hostBin, _ string) error { return fmt.Errorf("%s is not the same build as %s", bin, hostBin) }
		}, "release v0.1.5: atl-linux-arm64: "},
	} {
		t.Run(c.name, func(t *testing.T) {
			u, host, comp, _ := macEnv(t, c.gh, key, true)
			if c.setup != nil {
				c.setup(u)
			}
			rel, err := u.Latest(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			err = u.Install(context.Background(), rel, host)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("Install error %v, want one containing %q", err, c.want)
			}
			for _, f := range []string{host, comp} {
				if got := readTest(t, f); got != "old|" {
					t.Errorf("%s changed to %q", f, got)
				}
				assertNoTemp(t, f)
			}
		})
	}
}

// TestCheckMachO: a Mac executable for the architecture asked passes.
func TestCheckMachO(t *testing.T) {
	dir := t.TempDir()
	header := func(name string, cpu macho.Cpu, typ macho.Type) string {
		p := filepath.Join(dir, name)
		var b bytes.Buffer
		_ = binary.Write(&b, binary.LittleEndian, macho.FileHeader{Magic: macho.Magic64, Cpu: cpu, Type: typ})
		b.Write(make([]byte, 4)) // the 64-bit header's reserved word
		if err := os.WriteFile(p, b.Bytes(), 0o755); err != nil {
			t.Fatal(err)
		}
		return p
	}
	arm := header("arm", macho.CpuArm64, macho.TypeExec)
	if err := CheckMachO(arm, "arm64"); err != nil {
		t.Errorf("arm64 executable: %v", err)
	}
	elf := filepath.Join(dir, "elf")
	if err := os.WriteFile(elf, []byte("\x7fELF\x02\x01\x01"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ path, arch, want string }{
		{arm, "amd64", arm + " is built for CpuArm64, not for amd64"},
		{header("intel", macho.CpuAmd64, macho.TypeExec), "arm64", "is built for CpuAmd64, not for arm64"},
		{header("object", macho.CpuArm64, macho.TypeObj), "arm64", "is not an executable"},
		{elf, "arm64", elf + " is not a macOS (Mach-O) binary"},
		{filepath.Join(dir, "missing"), "arm64", "no such file"},
	} {
		if err := CheckMachO(c.path, c.arch); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s for %s: %v, want %q", c.path, c.arch, err, c.want)
		}
	}
}
