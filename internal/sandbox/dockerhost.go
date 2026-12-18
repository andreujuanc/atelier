package sandbox

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// defaultSocket is the daemon's socket when nothing names another: the
// docker CLI's "default" context without $DOCKER_HOST.
const defaultSocket = "/var/run/docker.sock"

// FollowsContext reports whether UpstreamSocket follows the docker CLI's
// current context: on a host that is not Linux, where Docker Desktop,
// Colima and OrbStack each set a context of their own, whose socket is not
// always linked at defaultSocket. Not on Linux, where the upstream stays
// $DOCKER_HOST's or the system daemon's: a context there names a daemon
// the unix transport does not work with (Docker Desktop for Linux's, in a
// VM) or atl does not support (a rootless one); atl doctor warns of it.
var FollowsContext = runtime.GOOS != "linux"

// UpstreamSocket is the host daemon's socket, the gate's upstream: the unix
// socket $DOCKER_HOST names, else, where FollowsContext, the current docker
// context's endpoint ($DOCKER_CONTEXT, else the CLI config's
// currentContext) when it is a unix socket; else defaultSocket. An endpoint
// that is no unix socket (tcp://, ssh://) is not one the gate can proxy:
// atl doctor says so.
func UpstreamSocket() string { return upstreamSocket(FollowsContext) }

func upstreamSocket(followContext bool) string {
	if h := os.Getenv("DOCKER_HOST"); h != "" {
		if p, ok := strings.CutPrefix(h, "unix://"); ok {
			return p
		}
		return defaultSocket
	}
	if !followContext {
		return defaultSocket
	}
	if p, ok := strings.CutPrefix(contextHost(), "unix://"); ok && p != "" {
		return p
	}
	return defaultSocket
}

// contextHost is the docker endpoint of the docker CLI's current context,
// read from its context store as the CLI does; "" for the default context
// or what cannot be read.
func contextHost() string {
	dir := os.Getenv("DOCKER_CONFIG")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		dir = filepath.Join(home, ".docker")
	}
	name := os.Getenv("DOCKER_CONTEXT")
	if name == "" {
		var cfg struct{ CurrentContext string }
		if b, err := os.ReadFile(filepath.Join(dir, "config.json")); err != nil || json.Unmarshal(b, &cfg) != nil {
			return ""
		}
		name = cfg.CurrentContext
	}
	if name == "" || name == "default" {
		return ""
	}
	// A context's metadata is in a directory named by its name's digest.
	sum := sha256.Sum256([]byte(name))
	b, err := os.ReadFile(filepath.Join(dir, "contexts", "meta", hex.EncodeToString(sum[:]), "meta.json"))
	if err != nil {
		return ""
	}
	var meta struct {
		Endpoints struct {
			Docker struct{ Host string } `json:"docker"`
		}
	}
	if json.Unmarshal(b, &meta) != nil {
		return ""
	}
	return meta.Endpoints.Docker.Host
}

// LimaGateHost is the host as containers in a Lima VM (Colima's too) reach
// it: Lima's name for it. They do not have DefaultGateHost.
const LimaGateHost = "host.lima.internal"

// vmGateHost returns LimaGateHost and the VM's name when socket, the
// daemon's (UpstreamSocket), is one that Colima or Lima forwards from its
// VM; else "" and "". Colima's is <home>/<profile>/docker.sock, its home
// $COLIMA_HOME, ~/.colima or $XDG_CONFIG_HOME/colima (~/.config/colima);
// Lima's own (its docker templates') <home>/<instance>/sock/docker.sock, its
// home $LIMA_HOME or ~/.lima. Symlinks are resolved first: a
// /var/run/docker.sock linked to Colima's socket is Colima's. The path
// alone tells: the daemon is not asked.
func vmGateHost(socket string) (host, vm string) {
	socket = resolve(socket)
	if filepath.Base(socket) != "docker.sock" {
		return "", ""
	}
	home, _ := os.UserHomeDir()
	at := func(base string, elem ...string) string {
		if !filepath.IsAbs(base) {
			return ""
		}
		return filepath.Join(append([]string{base}, elem...)...)
	}
	isOne := func(dir string, homes ...string) bool {
		for _, h := range homes {
			if h != "" && dir == resolve(h) {
				return true
			}
		}
		return false
	}
	dir := filepath.Dir(socket)
	if isOne(filepath.Dir(dir), at(os.Getenv("COLIMA_HOME")), at(home, ".colima"),
		at(os.Getenv("XDG_CONFIG_HOME"), "colima"), at(home, ".config", "colima")) {
		return LimaGateHost, "Colima"
	}
	if filepath.Base(dir) == "sock" && isOne(filepath.Dir(filepath.Dir(dir)), at(os.Getenv("LIMA_HOME")), at(home, ".lima")) {
		return LimaGateHost, "Lima"
	}
	return "", ""
}

// resolve is p with its symlinks resolved, as far as it exists: what is not
// there is joined to its resolved parent.
func resolve(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	if d := filepath.Dir(p); d != p {
		return filepath.Join(resolve(d), filepath.Base(p))
	}
	return p
}
