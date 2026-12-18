package sandbox

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// TestUpstreamSocket: where it follows docker contexts (not on Linux), the
// socket the docker CLI would use, as it picks it: $DOCKER_HOST, else
// $DOCKER_CONTEXT's, else the config's current context's endpoint; a unix
// one only, else /var/run/docker.sock. Where it does not (Linux), contexts
// change nothing: $DOCKER_HOST's unix socket, else /var/run/docker.sock.
func TestUpstreamSocket(t *testing.T) {
	if FollowsContext != (runtime.GOOS != "linux") {
		t.Errorf("FollowsContext %v on %s", FollowsContext, runtime.GOOS)
	}
	cfg := t.TempDir()
	context := func(name, host string) {
		sum := sha256.Sum256([]byte(name))
		dir := filepath.Join(cfg, "contexts", "meta", hex.EncodeToString(sum[:]))
		must(t, os.MkdirAll(dir, 0o755))
		must(t, os.WriteFile(filepath.Join(dir, "meta.json"),
			[]byte(`{"Name":"`+name+`","Metadata":{},"Endpoints":{"docker":{"Host":"`+host+`","SkipTLSVerify":false}}}`), 0o644))
	}
	current := func(name string) {
		must(t, os.WriteFile(filepath.Join(cfg, "config.json"), []byte(`{"auths":{},"currentContext":"`+name+`"}`), 0o644))
	}
	context("colima", "unix:///Users/me/.colima/default/docker.sock")
	context("remote", "ssh://me@builder")
	t.Setenv("DOCKER_CONFIG", cfg)
	for _, c := range []struct{ host, ctx, current, want, linux string }{
		{"", "", "", "/var/run/docker.sock", ""},                                                   // no config.json
		{"", "", "default", "/var/run/docker.sock", ""},                                            // the default context
		{"", "", "colima", "/Users/me/.colima/default/docker.sock", "/var/run/docker.sock"},        // the current context
		{"", "", "gone", "/var/run/docker.sock", ""},                                               // a context without metadata
		{"", "", "remote", "/var/run/docker.sock", ""},                                             // no unix socket
		{"", "colima", "default", "/Users/me/.colima/default/docker.sock", "/var/run/docker.sock"}, // $DOCKER_CONTEXT first
		{"unix:///run/d.sock", "colima", "colima", "/run/d.sock", ""},                              // $DOCKER_HOST first
		{"tcp://127.0.0.1:2375", "", "colima", "/var/run/docker.sock", ""},                         // ... even when not a unix socket
	} {
		os.Remove(filepath.Join(cfg, "config.json"))
		if c.current != "" {
			current(c.current)
		}
		t.Setenv("DOCKER_HOST", c.host)
		t.Setenv("DOCKER_CONTEXT", c.ctx)
		if c.linux == "" {
			c.linux = c.want
		}
		if got := upstreamSocket(true); got != c.want {
			t.Errorf("following contexts: DOCKER_HOST %q, DOCKER_CONTEXT %q, current %q: %s, want %s", c.host, c.ctx, c.current, got, c.want)
		}
		if got := upstreamSocket(false); got != c.linux {
			t.Errorf("not following contexts: DOCKER_HOST %q, DOCKER_CONTEXT %q, current %q: %s, want %s", c.host, c.ctx, c.current, got, c.linux)
		}
	}
}

// TestVMGateHost: a daemon socket that Colima (in any profile, under any of
// its homes) or Lima forwards, directly or by a symlink, has Lima's name for
// the host; any other socket none.
func TestVMGateHost(t *testing.T) {
	tmp := t.TempDir()
	home := filepath.Join(tmp, "home")
	t.Setenv("HOME", home)
	t.Setenv("COLIMA_HOME", filepath.Join(tmp, "colima"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "xdg"))
	t.Setenv("LIMA_HOME", filepath.Join(tmp, "lima"))
	for _, c := range []struct{ path, link, vm string }{
		{"home/.colima/default/docker.sock", "", "Colima"},
		{"home/.colima/work/docker.sock", "", "Colima"}, // another profile
		{"home/.config/colima/default/docker.sock", "", "Colima"},
		{"xdg/colima/default/docker.sock", "", "Colima"},
		{"colima/default/docker.sock", "", "Colima"}, // $COLIMA_HOME
		{"run/docker.sock", "home/.colima/default/docker.sock", "Colima"},
		{"home/.lima/docker/sock/docker.sock", "", "Lima"},
		{"lima/docker/sock/docker.sock", "", "Lima"}, // $LIMA_HOME
		{"home/.colima/default/containerd.sock", "", ""},
		{"home/.colima/docker.sock", "", ""},
		{"home/.colima/_lima/colima/sock/docker.sock", "", ""},
		{"home/.lima/docker/docker.sock", "", ""},
		{"home/.docker/run/docker.sock", "", ""}, // Docker Desktop
		{"home/.orbstack/run/docker.sock", "", ""},
		{"run/docker.sock", "", ""},
		{"run/docker.sock", "home/.docker/run/docker.sock", ""},
	} {
		p := filepath.Join(tmp, c.path)
		os.RemoveAll(p)
		must(t, os.MkdirAll(filepath.Dir(p), 0o755))
		if c.link != "" {
			target := filepath.Join(tmp, c.link)
			must(t, os.MkdirAll(filepath.Dir(target), 0o755))
			must(t, os.WriteFile(target, nil, 0o600))
			must(t, os.Symlink(target, p))
		} else {
			must(t, os.WriteFile(p, nil, 0o600))
		}
		host, vm := vmGateHost(p)
		want := ""
		if c.vm != "" {
			want = LimaGateHost
		}
		if host != want || vm != c.vm {
			t.Errorf("%s (-> %q): %q %q; want %q %q", c.path, c.link, host, vm, want, c.vm)
		}
	}
	// A socket not there (the daemon down) is told by its path alone.
	if host, vm := vmGateHost(filepath.Join(tmp, "colima", "gone", "docker.sock")); host != LimaGateHost || vm != "Colima" {
		t.Errorf("a socket not there: %q %q", host, vm)
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
