package sandbox

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
)

// defaultSocket is the daemon's socket when nothing names another: the
// docker CLI's "default" context without $DOCKER_HOST.
const defaultSocket = "/var/run/docker.sock"

// UpstreamSocket is the host daemon's socket, the one the docker CLI (which
// atl's own docker calls run) talks to: $DOCKER_HOST, else the current
// docker context's endpoint ($DOCKER_CONTEXT, else the CLI config's
// currentContext), when it is a unix socket; else defaultSocket. Docker
// Desktop, Colima and OrbStack each set a context of their own, whose
// socket is not always linked at defaultSocket. An endpoint that is no
// unix socket (tcp://, ssh://) is not one the gate can proxy: atl doctor
// says so.
func UpstreamSocket() string {
	if h := os.Getenv("DOCKER_HOST"); h != "" {
		if p, ok := strings.CutPrefix(h, "unix://"); ok {
			return p
		}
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
