// Package sandbox runs a task's Claude sessions in the task's own Docker
// container instead of next to atl, and gives that container a gated Docker
// socket (see Gate) in place of the host's.
//
// It is on by default; $ATL_SANDBOX=off switches it off for a workspace
// (a way out while it is new, going away). The image comes
// from the task's project (`image = "..."`), else $ATL_SANDBOX_IMAGE, else
// the workspace's own DefaultImage-<workspace> (DefaultImage while that
// is not built, and without a workspace); it needs a harness and a shell,
// and should have the same user as the one running atl (atelier's images
// do).
package sandbox

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/andreujuanc/atelier/internal/atomicfile"
)

// DefaultImage is atelier's shared task image, which `atl image build`
// (BuildImage) builds for the user (internal/image): the task image
// without a workspace, and of a workspace whose own DefaultImage-<workspace>
// is not built yet (workspace.Image).
const DefaultImage = "atelier-task"

// AtlImage reports whether image is a name `atl image build` builds for the
// user, which is never pulled: DefaultImage, or a workspace's own
// DefaultImage-<workspace> (workspace.Image).
func AtlImage(image string) bool {
	rest, ok := strings.CutPrefix(image, DefaultImage+"-")
	return image == DefaultImage || (ok && rest != "" && !strings.ContainsAny(rest, ":/@"))
}

// BuildImage is the command that builds the workspace's task image (its
// own DefaultImage-<workspace>, with the harnesses its [harnesses.*] tables
// enable, unless $ATL_SANDBOX_IMAGE names another) for the user running
// it, on atelier's published base image: no checkout needed.
const BuildImage = "atl image build"

// ImageMissing reports whether image is not on the Docker daemon.
func ImageMissing(ctx context.Context, run Runner, image string) (bool, error) {
	_, err := run(ctx, "image", "inspect", "--format", "{{.Id}}", image)
	if noSuch(err) {
		return true, nil
	}
	return false, err
}

// Where a task container finds what atl gives it.
const (
	RunMount = "/run/atl"                // the task's run dir, read-only
	InSocket = RunMount + "/docker.sock" // the gate
	InBin    = RunMount + "/bin/atl"     // the atl binary that created the container
	// InEnv is set (to the sandbox ID) in every task container. atl running
	// in there opens no database: hooks, the status line, note, notes, push
	// and fetch ask the task's gate (see Control), everything else is refused.
	InEnv = "ATL_SANDBOX_ID"
)

// Labels atl puts on a container it makes: the hash of its spec
// (Spec.Hash), and with a relay the version of the gate's protocol it
// speaks (GateProtocol).
const (
	labelSpec  = "atelier.spec"
	labelRelay = "atelier.relay"
)

// Config is the workspace's sandbox setting; nil means tasks run next to atl.
type Config struct {
	Image string // default task image
	// Mounts are the host paths every task gets read-only, symlinks
	// resolved ($ATL_SANDBOX_MOUNTS, see ROMounts; FromEnv leaves it empty).
	Mounts []string
	// Transport is how containers reach their gates ($ATL_GATE_TRANSPORT,
	// see TransportFromEnv).
	Transport Transport
}

// FromEnv reads $ATL_SANDBOX, $ATL_SANDBOX_IMAGE and the gate's transport
// (TransportFromEnv). The sandbox is on unless $ATL_SANDBOX is "off" (a way
// out while the sandbox is new; it is going away): unset, empty and
// "docker" all mean on, and any other value is an error (a typo must not
// pick a mode). It returns nil when the sandbox is off, and also inside a
// task container, where there is nothing to launch.
func FromEnv() (*Config, error) {
	switch v := strings.ToLower(strings.TrimSpace(os.Getenv("ATL_SANDBOX"))); v {
	case "off":
		return nil, nil
	case "", "docker":
	default:
		return nil, fmt.Errorf("$ATL_SANDBOX=%q: want docker (the default, also when unset) or off", v)
	}
	if Inside() {
		return nil, nil
	}
	image := strings.TrimSpace(os.Getenv("ATL_SANDBOX_IMAGE"))
	if image == "" {
		image = DefaultImage
	}
	t, err := TransportFromEnv()
	if err != nil {
		return nil, err
	}
	return &Config{Image: image, Transport: t}, nil
}

// Inside reports whether this process runs in a task container.
func Inside() bool { return os.Getenv(InEnv) != "" }

func shortHash(s string, n int) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])[:n]
}

// ID names a task's sandbox on the Docker daemon: the slug plus a short hash
// of the task dir, so equal slugs in two workspaces on one daemon differ.
func ID(slug, taskDir string) string { return slug + "-" + shortHash(taskDir, 6) }

// ContainerName is the name of the task container of sandbox id.
func ContainerName(id string) string { return "atl-" + id }

// reservedName matches every ContainerName: atl-<slug>-<6 hex digits>.
var reservedName = regexp.MustCompile(`(?i)^atl-.+-[0-9a-f]{6}$`)

// ReservedName reports whether a container name given to Docker would be
// in the pattern of ContainerName, which only atl may use (see Gate). It
// reads the name as dockerd may: with any leading slash, in any case.
// (dockerd strips one leading slash and refuses a second, and its names are
// case-sensitive; both are covered with room to spare.)
func ReservedName(name string) bool {
	return reservedName.MatchString(strings.TrimLeft(name, "/"))
}

// ComposeProject is the Docker name namespace of sandbox id: atl sets it as
// the task container's $COMPOSE_PROJECT_NAME, and the task's gate allows
// new network and volume names, compose project labels and container
// names in the pattern of any task's namespace (Namespaced) only in it
// (see InNamespace). It is atl_ and the 6 hex digits of the ID (the hash
// of the task dir); an ID not made by ID gets a hash of its own. Every
// namespace has the same length, so none is a prefix of another's; and
// its underscore keeps it apart from ContainerName's atl-.
func ComposeProject(id string) string {
	hash := id[strings.LastIndexByte(id, '-')+1:]
	if !composeHash.MatchString(hash) {
		hash = shortHash(id, 6)
	}
	return "atl_" + hash
}

var composeHash = regexp.MustCompile(`^[0-9a-f]{6}$`)

// namespaced matches every name in the pattern of a ComposeProject
// namespace, in any case and with any leading slash.
var namespaced = regexp.MustCompile(`(?i)^/*atl_[0-9a-f]{6}($|[-_])`)

// InNamespace reports whether name, a network, volume or compose project
// name, is in namespace ns (a ComposeProject): ns itself, or ns followed
// by - or _ and more. It compares exactly, as dockerd and compose do (the
// case counts: compose project names are lower case).
func InNamespace(ns, name string) bool {
	return name == ns || strings.HasPrefix(name, ns+"-") || strings.HasPrefix(name, ns+"_")
}

// Namespaced reports whether name is in the pattern of any task's
// namespace (see ComposeProject), in any case and with any leading slash.
func Namespaced(name string) bool { return namespaced.MatchString(name) }

// Mount is a bind mount of a host path into the task container.
type Mount struct {
	Src, Dst string
	RO       bool
}

// Spec describes a task container.
type Spec struct {
	ID, Image string
	User      string // "uid:gid"
	Workdir   string
	Mounts    []Mount
	Env       map[string]string
	// Labels are put on the container, and are part of the hash: what the
	// container must be replaced for when it changes though nothing else
	// of its command line does (a file mounted at the same place replaced
	// on the host by a rename, which a running container never sees).
	Labels map[string]string
	// NoPull: docker run never pulls the image (--pull=never); it must be
	// on the daemon already, built or pulled by the user.
	NoPull bool
	// PriorImages are names the same image had before (a workspace's own
	// image replacing the shared one): a container whose spec differs only
	// by one is stale for its image alone (Ensure: busy(true)). Not part of
	// the hash.
	PriorImages []string
	// ImageID is the ID Image has now (ImageID), if the caller knows it
	// already: Ensure then does not ask docker for it again. Not part of
	// the hash.
	ImageID string
	// Relay, set by Transport.Configure for the tcp transport, has the
	// container run `atl relay` (RelayMain) as its main command, with
	// RelayDir for its sockets; nil (unix): it only sleeps, and uses the
	// gate's sockets at RunMount.
	Relay *Relay
}

// Relay is the relay of a container of the tcp transport.
type Relay struct {
	// Volume is the named volume at RelayDir (RelayVolume), which Ensure
	// creates as a tmpfs of the container's user: nested containers mount
	// the relay's Docker socket from it. "": a tmpfs of the container's
	// own (the assistant's, which has no Docker).
	Volume string
	// HostGateway maps DefaultGateHost to the host (Docker's host-gateway):
	// on Linux, where Docker does not have that name by itself.
	HostGateway bool
}

// Hash identifies the spec; it is stored on the container (label
// atelier.spec) to notice that the container predates a change.
func (s Spec) Hash() string { return shortHash(strings.Join(s.runArgs(""), "\x00"), 16) }

// RunArgs is the docker command line that creates the container. It only
// sleeps, or with Relay runs the relay: sessions are started in it with
// docker exec.
func (s Spec) RunArgs() []string { return s.runArgs(s.Hash()) }

func (s Spec) runArgs(hash string) []string {
	args := []string{"run", "-d", "--init", "--name", ContainerName(s.ID),
		"--label", LabelAgent + "=" + s.ID}
	if s.NoPull {
		args = append(args, "--pull=never")
	}
	if hash != "" {
		args = append(args, "--label", labelSpec+"="+hash)
	}
	for _, k := range slices.Sorted(maps.Keys(s.Labels)) {
		args = append(args, "--label", k+"="+s.Labels[k])
	}
	if s.User != "" {
		args = append(args, "--user", s.User)
	}
	if s.Workdir != "" {
		args = append(args, "--workdir", s.Workdir)
	}
	for _, m := range s.Mounts {
		v := "type=bind,src=" + m.Src + ",dst=" + m.Dst
		if m.RO {
			v += ",readonly"
		}
		args = append(args, "--mount", v)
	}
	keys := make([]string, 0, len(s.Env))
	for k := range s.Env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		args = append(args, "--env", k+"="+s.Env[k])
	}
	if s.Relay == nil {
		return append(args, s.Image, "sleep", "infinity")
	}
	// Part of the hash: a container whose relay speaks another version is
	// replaced (Ensure), as is one whose command line changed.
	args = append(args, "--label", labelRelay+"="+GateProtocol)
	if s.Relay.HostGateway {
		args = append(args, "--add-host", DefaultGateHost+":host-gateway")
	}
	if s.Relay.Volume != "" {
		args = append(args, "--mount", "type=volume,src="+s.Relay.Volume+",dst="+RelayDir)
	} else {
		args = append(args, "--tmpfs", RelayDir+":"+s.relayTmpfsOptions())
	}
	return append(args, s.Image, InBin, "relay")
}

// relayTmpfsOptions are the options of the tmpfs at RelayDir (its own, or
// the relay volume's): the container's user's alone, as the run dir is.
func (s Spec) relayTmpfsOptions() string {
	o := "mode=0700"
	if uid, gid, ok := strings.Cut(s.User, ":"); ok {
		o += ",uid=" + uid + ",gid=" + gid
	}
	return o
}

// ExecArgv is the command for a tmux window that runs argv in the task
// container, named by the full ID Ensure returned (not by its name, which
// is only checked there), in workdir. The variables named in envKeys are
// passed on from the window's environment; an entry NAME=VALUE sets NAME to
// VALUE. The atl binary of the run dir
// comes first on PATH, so `atl` in the container is the atl that made it,
// and so does its wl-copy, the copy relay, which $WAYLAND_DISPLAY (set to
// CopyDisplay) makes Claude Code use (see CopyMain).
//
// docker's default detach sequence starts with ctrl-p, which it then holds
// back until the next key; an unlikely sequence keeps ctrl-p usable.
func ExecArgv(container, workdir string, envKeys, argv []string) []string {
	out := []string{"docker", "exec", "-it", "--detach-keys", "ctrl-^,ctrl-^,ctrl-^", "-w", workdir}
	keys := append([]string{"TERM", "COLORTERM", "COLORFGBG", "NO_COLOR"}, envKeys...)
	sort.Strings(keys)
	for i, k := range keys {
		if i == 0 || k != keys[i-1] {
			out = append(out, "-e", k)
		}
	}
	out = append(out, container, "sh", "-c", `PATH=`+filepath.Dir(InBin)+`:$PATH WAYLAND_DISPLAY=`+CopyDisplay+` exec "$@"`, "atl-exec")
	return append(out, argv...)
}

// PipeExecArgv is the command that runs argv in container (its full ID)
// with no terminal: stdin is passed on (docker exec -i), stdout and stderr
// come back. The variables named in envKeys are passed on from the
// command's environment, by name, so their values are on no command line.
func PipeExecArgv(container string, envKeys, argv []string) []string {
	out := []string{"docker", "exec", "-i"}
	keys := slices.Clone(envKeys)
	sort.Strings(keys)
	for _, k := range slices.Compact(keys) {
		out = append(out, "-e", k)
	}
	out = append(out, container)
	return append(out, argv...)
}

// windowScript runs, where atl runs, as the command of a session's tmux
// window: it starts docker exec (its arguments after the first) so that
// the terminal size Claude sees in the task container is right from its
// first frame and follows every change of the window's size.
//
// docker exec -t reads the window's size when it creates the exec, sends it
// once more right after the start, and only then listens for SIGWINCH: a
// resize in between is lost for good, and Claude keeps a detached window's
// 80x24 in a larger terminal until the next resize. atl attaching the
// terminal right after it created the window (atl open, the TUI's Enter)
// lands there often. So:
//   - with $1 = attach (an attach follows), it waits, up to 10 seconds,
//     for a client on the window's tmux session before it starts docker
//     exec, which then reads the size the window has with that client;
//   - a helper sends docker exec SIGWINCH 1, 3 and 7 seconds after it
//     started, which makes it send the window's current size again: a
//     resize during its start (a client attaching from elsewhere then) is
//     made good. The helper holds none of the window's terminal, and ends
//     with docker exec (the hangup the window's end brings) or at the first
//     signal that finds it gone.
//
// It needs sh, tmux, sleep and kill, where atl runs.
const windowScript = `if [ "$1" = attach ]; then
	i=0
	while [ $i -lt 100 ]; do
		n=$(tmux display-message -p -t "$TMUX_PANE" '#{session_attached}' 2> /dev/null) || break
		[ "${n:-0}" = 0 ] || break
		sleep 0.1 2> /dev/null || { sleep 1; i=$((i + 9)); }
		i=$((i + 1))
	done
fi
shift
pid=$$
(for d in 1 2 4; do sleep $d; kill -WINCH $pid || exit 0; done) < /dev/null > /dev/null 2>&1 &
exec "$@"`

// WindowArgv wraps exec, the docker exec command of ExecArgv, as the
// command of a session's tmux window (see windowScript). attach says that
// atl attaches a terminal to the window's tmux session right after it is
// created: docker exec then waits for that client.
func WindowArgv(attach bool, exec []string) []string {
	mode := "detached"
	if attach {
		mode = "attach"
	}
	return append([]string{"sh", "-c", windowScript, "atl-window", mode}, exec...)
}

// sessionScript ends, in a task container, the processes of a session:
// those whose environment has ATL_SESSION=<session>, which ExecArgv's
// window passes to Claude and Claude's children inherit (a dev server it
// started in the background included). TERM first, KILL after 5 seconds.
// It runs with plain sh, tr and grep as the container's user, whose
// processes the session's are: root in the container could not read their
// /proc/<pid>/environ (that takes CAP_SYS_PTRACE, which containers do not
// have). atl reads nothing of what it prints (the container is the task's).
//
// Arguments: mode (kill or end), session, and for tests the parent PID of
// a root (default 0) and how long end waits (default 120 seconds).
//
// kill ends them all. end is for a session whose Claude is ending: the
// session's roots, the processes docker exec started for it (their parent
// is outside the container, so their parent PID reads 0 in it: Claude, the
// window's command), are waited for to exit, up to the wait; then the rest
// is ended, unless a root of the session runs again (a resume started it
// anew). A root that is still there after the wait means the session goes
// on (a SessionEnd for /clear, or a nested claude): nothing is touched.
// Processes of other sessions never carry this session's ATL_SESSION.
const sessionScript = `mode=$1 s="ATL_SESSION=$2" rootppid=${3:-0} wait=${4:-120}
# scan: the session's processes but this script, one per line, roots as r<pid>
scan() {
	for d in /proc/[0-9]*; do
		p=${d#/proc/}
		[ "$p" = "$$" ] && continue
		tr '\0' '\n' 2> /dev/null < "$d/environ" | grep -qx -- "$s" || continue
		if grep -qx "PPid:[[:space:]]*$rootppid" "$d/status" 2> /dev/null; then echo "r$p"; else echo "$p"; fi
	done
}
if [ "$mode" = end ]; then
	set -- $(scan | grep '^r' | tr -d r)
	i=0
	while [ $# -gt 0 ]; do
		[ $i -ge "$wait" ] && exit 0
		sleep 1
		i=$((i + 1))
		for p in "$@"; do
			shift
			tr '\0' '\n' 2> /dev/null < "/proc/$p/environ" | grep -qx -- "$s" && set -- "$@" "$p"
		done
	done
fi
i=0
while :; do
	l=$(scan)
	[ "$mode" = end ] && echo "$l" | grep -q '^r' && exit 0
	set -- $(echo "$l" | tr -d r)
	[ $# -eq 0 ] && exit 0
	case $i in
	0) kill -TERM "$@" 2> /dev/null ;;
	5) kill -KILL "$@" 2> /dev/null; exit 0 ;;
	esac
	sleep 1
	i=$((i + 1))
done`

// KillSessionArgs are the docker arguments that end, in the task container
// (by the full ID Agent found), every process of the session with id
// session (sessionScript, mode kill). When the docker exec client of a
// window dies (the window is closed, tmux or the box restarts), dockerd
// leaves what it started running; this is what stands in for the hangup
// the window's death used to be.
func KillSessionArgs(container string, session int64) []string {
	return append([]string{"exec", container}, sessionCmd("kill", session)...)
}

// EndSessionCmd is the command that ends, in the task container, what
// session left running once its Claude has exited, and nothing while it
// runs (sessionScript, mode end). The gate starts it, detached, when
// Claude reports the session's end (SessionEnd), which Claude does before
// it exits.
func EndSessionCmd(session int64) []string { return sessionCmd("end", session) }

func sessionCmd(mode string, session int64) []string {
	return []string{"sh", "-c", sessionScript, "atl-" + mode + "-session", mode, strconv.FormatInt(session, 10)}
}

// Runner runs the docker CLI with args and returns its trimmed stdout; a
// failure carries docker's stderr.
type Runner func(ctx context.Context, args ...string) (string, error)

// Docker is the Runner that calls the docker binary on PATH.
func Docker(ctx context.Context, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "docker", args...)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return "", fmt.Errorf("docker %s: %s", args[0], msg)
	}
	return strings.TrimSpace(string(out)), nil
}

// noSuchObject is docker's (and the gate's) answer for an object that is
// not there: "No such image: x", "No such container: x", "No such object:
// x". It names the kind so that a failure to reach the daemon ("dial unix
// ...: no such file or directory", "lookup ...: no such host") is no match.
var noSuchObject = regexp.MustCompile(`(?i)\bno such (container|image|object|volume|network|exec)\b`)

func noSuch(err error) bool {
	return err != nil && noSuchObject.MatchString(err.Error())
}

// AgentContainer is the task container of a sandbox as Docker has it.
type AgentContainer struct {
	ID      string // full ID: what atl addresses it by once checked
	Running bool
	Hash    string // its atelier.spec label (see Spec.Hash)
	// Relay is its atelier.relay label: the version of the gate's protocol
	// its relay speaks (GateProtocol). "": it has no relay (the unix
	// transport), or was made before atl put the label on.
	Relay string
	// Image is the ID of the image it was made from (docker inspect's
	// .Image). The spec names the image, not its ID, so this is what tells
	// that the image was rebuilt under that name since (OnOldImage).
	Image string
}

// OnOldImage reports whether c was made from another image than the one
// named image is now: it was rebuilt (or pulled anew) under that name
// since. Docker has the ID for every container, so this also tells for
// those made before atl asked. Not when either ID cannot be told (the
// image is not on the daemon, docker fails): then only the spec decides.
func (c AgentContainer) OnOldImage(ctx context.Context, run Runner, image string) bool {
	if c.Image == "" {
		return false
	}
	cur, err := ImageID(ctx, run, image)
	return err == nil && c.OlderThan(cur)
}

// OlderThan reports whether c was made from another image than the one
// with ID current (ImageID); not when either is unknown ("").
func (c AgentContainer) OlderThan(current string) bool {
	return c.Image != "" && current != "" && current != c.Image
}

// onOldImage is OnOldImage for spec's image, by the ID spec has for it
// (Spec.ImageID) if any.
func (c AgentContainer) onOldImage(ctx context.Context, run Runner, spec Spec) bool {
	if spec.ImageID != "" {
		return c.OlderThan(spec.ImageID)
	}
	return c.OnOldImage(ctx, run, spec.Image)
}

// ImageID returns the ID of the image named image (docker image inspect),
// docker's "No such" error (IsNoSuch) when it is not on the daemon.
func ImageID(ctx context.Context, run Runner, image string) (string, error) {
	return run(ctx, "image", "inspect", "--format", "{{.Id}}", image)
}

// ErrNotAgent wraps the error of Agent for a container that has the task
// container's name but is not atl's.
var ErrNotAgent = errors.New("not atl's")

// Agent finds the task container of sandbox id by its name and checks that
// atl made it: it carries atelier.agent=<id> and no atelier.task label. A
// task cannot give a container that name through its gate (ReservedName)
// nor the atelier.agent label, but a container takes over the labels of its
// image, which a task can build; so a container of any task carries
// atelier.task, which the gate sets on everything a task creates. A
// container that fails the check is an error wrapping ErrNotAgent, one line
// that names it. One that does not exist is docker's "No such" error
// (IsNoSuch).
func Agent(ctx context.Context, run Runner, id string) (AgentContainer, error) {
	name := ContainerName(id)
	out, err := run(ctx, "inspect", "--type", "container", "--format", agentFormat, name)
	if err != nil {
		return AgentContainer{}, err
	}
	return parseAgent(out, name, id)
}

// agentFormat is the docker inspect format of Agent and Agents: one line
// per container, which parseAgent reads.
const agentFormat = `{{.Id}} {{.State.Running}} {{.Image}} {{json .Config.Labels}}`

// parseAgent reads line, docker inspect's answer (agentFormat) for the
// container named name, and checks that it is the task container of
// sandbox id (see Agent).
func parseAgent(line, name, id string) (AgentContainer, error) {
	fields := strings.SplitN(line, " ", 4)
	var labels map[string]string
	if len(fields) != 4 || json.Unmarshal([]byte(fields[3]), &labels) != nil || !fullID(fields[0]) {
		return AgentContainer{}, fmt.Errorf("docker inspect %s: unexpected answer", name)
	}
	if _, isTasks := labels[LabelTask]; labels[LabelAgent] != id || isTasks {
		return AgentContainer{}, fmt.Errorf("container %s (%.12s) is %w: it lacks the label %s=%s or has a label %s; "+
			"atl neither uses nor removes it: remove or rename it yourself", name, fields[0], ErrNotAgent, LabelAgent, id, LabelTask)
	}
	return AgentContainer{ID: fields[0], Running: fields[1] == "true", Image: fields[2], Hash: labels[labelSpec], Relay: labels[labelRelay]}, nil
}

// Agents is Agent for the sandboxes ids at once, in two docker calls
// however many there are: docker ps lists the containers that carry the
// atelier.agent label, and one docker inspect reads those named after one
// of ids. A container removed in between is skipped: then each is
// inspected alone, as docker's failure drops what it told of the others.
// found has the task containers that pass Agent's check, by sandbox ID;
// bad the error of each one that does not (wrapping ErrNotAgent) or whose
// answer cannot be read. An id with no container is in neither; nor is
// one whose container lacks the atelier.agent label altogether, which
// Agent refuses (ErrNotAgent) and atl never uses. err is docker's
// failure, with nothing else told.
func Agents(ctx context.Context, run Runner, ids []string) (found map[string]AgentContainer, bad map[string]error, err error) {
	found, bad = map[string]AgentContainer{}, map[string]error{}
	if len(ids) == 0 {
		return found, bad, nil
	}
	want := make(map[string]string, len(ids)) // container name → sandbox ID
	for _, id := range ids {
		want[ContainerName(id)] = id
	}
	out, err := run(ctx, "ps", "-a", "--no-trunc", "--filter", "label="+LabelAgent, "--format", "{{.ID}} {{.Names}}")
	if err != nil {
		return nil, nil, err
	}
	of := map[string]string{} // container ID → sandbox ID
	var cids []string
	for _, line := range strings.Split(out, "\n") {
		cid, names, _ := strings.Cut(strings.TrimSpace(line), " ")
		for _, n := range strings.Split(names, ",") {
			if id, ok := want[n]; ok && of[cid] == "" {
				of[cid] = id
				cids = append(cids, cid)
			}
		}
	}
	if len(cids) == 0 {
		return found, bad, nil
	}
	inspect := func(cids ...string) (string, error) {
		return run(ctx, append([]string{"inspect", "--type", "container", "--format", agentFormat}, cids...)...)
	}
	out, err = inspect(cids...)
	if IsNoSuch(err) {
		var outs []string
		for _, cid := range cids {
			o, err := inspect(cid)
			if IsNoSuch(err) {
				continue
			}
			if err != nil {
				return nil, nil, err
			}
			outs = append(outs, o)
		}
		out, err = strings.Join(outs, "\n"), nil
	}
	if err != nil {
		return nil, nil, err
	}
	for _, line := range strings.Split(out, "\n") {
		if line == "" {
			continue
		}
		cid, _, _ := strings.Cut(line, " ")
		id, ok := of[cid]
		if !ok {
			return nil, nil, errors.New("docker inspect: unexpected answer")
		}
		if c, err := parseAgent(line, ContainerName(id), id); err != nil {
			bad[id] = err
		} else {
			found[id] = c
		}
	}
	return found, bad, nil
}

// fullID reports whether s is a full Docker object ID: 64 hex digits.
func fullID(s string) bool {
	if len(s) != 64 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

// IsNoSuch reports whether err is docker's "No such <kind>" (container,
// image, object, ...) error: the object is not there. An error reaching the
// daemon is not one, even when it says "no such file or directory" or "no
// such host".
func IsNoSuch(err error) bool { return noSuch(err) }

// inUseObject is docker's refusal, without -f, to remove an object
// something uses: a volume a container mounts ("volume is in use"), an
// image or a tag of it a container runs, or an image others are built on
// ("conflict: unable to remove repository reference", "conflict: unable
// to delete"), a network a container is connected to ("has active
// endpoints"). The docker CLI tells it by no exit status of its own (1,
// as any failure) nor any other structured way: only its message does,
// as for IsNoSuch.
var inUseObject = regexp.MustCompile(`(?i)\bvolume is in use\b|\bconflict: unable to (remove|delete)\b|\bhas active endpoints\b`)

// IsInUse reports whether err is docker's refusal to remove an object
// that is in use (see inUseObject): what a removal never forced keeps.
func IsInUse(err error) bool { return err != nil && inUseObject.MatchString(err.Error()) }

// Ensure makes the task container exist and run, and returns its full ID.
// A container made from another spec (the task's repos or the atl paths
// changed since, or its relay speaks another GateProtocol), or from an
// older image of the spec's image name (it was rebuilt since: OnOldImage;
// also from a spec that differs only by one of its PriorImages), is replaced unless busy reports that it is in use;
// then it is kept and stale is true. busy is told whether the
// image is all that changed (imageOnly), for which a caller may look
// harder: every rebuild makes such a container stale, its mounts are
// still right, and whatever runs in it would be lost.
//
// Only atl's own container is used, replaced or started (see Agent): a
// container that merely has the name is an error, and left alone.
//
// fresh, if not nil, runs right before a container is created, when no
// container of the task exists (any old one was removed): what it prepares
// for the container cannot be touched by the task meanwhile. Its error stops
// the creation.
//
// The container returned has a usable $HOME (makeHome): made when the
// container is created, and checked once per atl process when it is
// reused, since it may predate makeHome or its creator may have died first.
// Not in a container kept although its spec changed: its mounts are not
// the spec's (one kept for its image alone has them, and gets it).
func Ensure(ctx context.Context, run Runner, spec Spec, busy func(imageOnly bool) bool, fresh func() error) (container string, stale bool, err error) {
	create := func() (string, error) {
		if fresh != nil {
			if err := fresh(); err != nil {
				return "", err
			}
		}
		if err := spec.ensureRelayVolume(ctx, run); err != nil {
			return "", err
		}
		out, err := run(ctx, spec.RunArgs()...)
		if err != nil {
			if !strings.Contains(err.Error(), "already in use") {
				return "", err
			}
			// Lost a race with another atl creating it: take theirs, if it
			// is atl's, with its home made, in case that atl has not made it
			// yet or died first; left alone if that fails (it is theirs).
			c, err := Agent(ctx, run, spec.ID)
			if err != nil {
				return "", err
			}
			if !c.Running {
				if _, err := run(ctx, "start", c.ID); err != nil {
					return "", err
				}
			}
			if err := spec.makeHomeOnce(ctx, run, c.ID); err != nil {
				return "", err
			}
			return c.ID, nil
		}
		var id string
		if lines := strings.Fields(out); len(lines) > 0 && fullID(lines[len(lines)-1]) {
			id = lines[len(lines)-1] // docker run -d prints the ID last
		} else {
			c, err := Agent(ctx, run, spec.ID)
			if err != nil {
				return "", err
			}
			id = c.ID
		}
		if err := spec.makeHome(ctx, run, id); err != nil {
			// Removed, so that the next try makes it again.
			if _, rerr := run(ctx, "rm", "-f", id); rerr != nil && !noSuch(rerr) {
				err = errors.Join(err, rerr)
			}
			return "", err
		}
		homesMade.Store(id, true)
		return id, nil
	}
	c, err := Agent(ctx, run, spec.ID)
	switch {
	case noSuch(err):
		container, err = create()
		return container, false, err
	case err != nil:
		return "", false, err
	}
	specStale := c.Hash != spec.Hash()
	for _, img := range spec.PriorImages {
		prior := spec
		prior.Image = img
		if specStale && c.Hash == prior.Hash() {
			specStale = false // only the image's name changed: OnOldImage below
		}
	}
	if specStale || c.onOldImage(ctx, run, spec) {
		if c.Running && busy != nil && busy(!specStale) {
			if !specStale {
				if err := spec.makeHomeOnce(ctx, run, c.ID); err != nil {
					return "", false, err
				}
			}
			return c.ID, true, nil
		}
		if _, err := run(ctx, "rm", "-f", c.ID); err != nil && !noSuch(err) {
			return "", false, err
		}
		container, err = create()
		return container, false, err
	}
	if !c.Running {
		if _, err = run(ctx, "start", c.ID); err != nil {
			return "", false, err
		}
	}
	if err := spec.makeHomeOnce(ctx, run, c.ID); err != nil {
		return "", false, err
	}
	return c.ID, false, nil
}

// ensureRelayVolume makes the spec's relay volume (Relay.Volume), if it has
// one, ready for a new container: a tmpfs of the local driver with the
// spec's relayTmpfsOptions. docker run would otherwise create a plain one,
// root's, in which the relay, as the user, cannot make its sockets. It is
// labelled atelier.agent=<ID>, as atl's (no task can name a volume so, see
// RelayVolume), and atelier.task=<ID>, as the task's: what removes the
// task's volumes (Cleanup, atl res) removes it too, and the task's gate
// lets the task mount it, as it may its own volumes. One that is there is
// kept if it has both labels and these options; one with others (the
// user's UID changed) is replaced, unless a container still uses it. One
// without the labels is an error wrapping ErrNotAgent, and left alone.
func (s Spec) ensureRelayVolume(ctx context.Context, run Runner) error {
	if s.Relay == nil || s.Relay.Volume == "" {
		return nil
	}
	name := s.Relay.Volume
	opts := map[string]string{"type": "tmpfs", "device": "tmpfs", "o": s.relayTmpfsOptions()}
	out, err := run(ctx, "volume", "inspect", "--format", "{{json .Labels}} {{json .Options}}", name)
	switch {
	case noSuch(err):
	case err != nil:
		return err
	default:
		var labels, have map[string]string
		l, o, _ := strings.Cut(out, " ")
		if json.Unmarshal([]byte(l), &labels) != nil || json.Unmarshal([]byte(o), &have) != nil {
			return fmt.Errorf("docker volume inspect %s: unexpected answer", name)
		}
		if labels[LabelAgent] != s.ID || labels[LabelTask] != s.ID {
			return fmt.Errorf("volume %s is %w: it lacks the label %s=%s or %s=%s; "+
				"atl neither uses nor removes it: remove or rename it yourself", name, ErrNotAgent, LabelAgent, s.ID, LabelTask, s.ID)
		}
		if maps.Equal(have, opts) {
			return nil
		}
		if _, err := run(ctx, "volume", "rm", name); err != nil && !noSuch(err) {
			if IsInUse(err) {
				return fmt.Errorf("volume %s, the relay's of the task container, is for another user and still in use (by a container the task started that mounts the Docker socket): remove that container: %w", name, err)
			}
			return err
		}
	}
	args := []string{"volume", "create", "--driver", "local", "--label", LabelAgent + "=" + s.ID, "--label", LabelTask + "=" + s.ID}
	for _, k := range slices.Sorted(maps.Keys(opts)) {
		args = append(args, "--opt", k+"="+opts[k])
	}
	_, err = run(ctx, append(args, name)...)
	return err
}

// homeScript makes $HOME a directory of the user $1 ("uid:gid"), and hands
// that user the root-owned directories strictly between $HOME and the mount
// points $2... below it (docker makes them, as root, to mount something
// there). It runs as root in the container, and only ever changes the
// container's own file system: nothing when a mount is $HOME or above it;
// never a mount point, nor anything in a mount; never through a symlink
// (it stops at one, and chown -h). It changes nothing that is right already.
const homeScript = `set -f
u=$1 uid=${1%%:*}
shift
owns() { set -- $(ls -dn -- "$1"); [ "$3" = "$uid" ]; }
for o do
	case $HOME in "$o" | "$o"/*) exit 0 ;; esac
done
if [ ! -e "$HOME" ] && [ ! -L "$HOME" ]; then
	mkdir -p -- "$HOME" || exit
fi
if [ ! -L "$HOME" ] && ! owns "$HOME"; then
	chown -h -- "$u" "$HOME" || exit
fi
for m do
	case $m in "$HOME"/*) ;; *) continue ;; esac
	d=$HOME rest=${m#"$HOME"/}
	while :; do
		case $rest in */*) ;; *) break ;; esac
		d=$d/${rest%%/*} rest=${rest#*/}
		if [ -L "$d" ] || [ ! -d "$d" ]; then break; fi
		in=
		for o do
			case $d in "$o" | "$o"/*) in=1 ;; esac
		done
		if [ -n "$in" ]; then break; fi
		if [ -O "$d" ] && ! owns "$d"; then
			chown -h -- "$u" "$d" || exit
		fi
	done
done
`

// makeHome makes the spec's $HOME, in container id, a directory the spec's
// user owns, with the root-owned directories docker made below it for mount
// points handed to that user too (homeScript). $HOME is the home dir of the
// user running atl, which the image has only when built for that path:
// atelier's images put the user's home in /home/<user>, so on a host where
// it is elsewhere (/var/home/<user>, /Users/<user>) it would be missing, or
// a root-owned directory docker made to mount something below it, and what
// writes to ~/.cache, ~/.npm or ~/.config would fail. Without $HOME or a
// user in the spec it does nothing.
func (s Spec) makeHome(ctx context.Context, run Runner, id string) error {
	home := s.Env["HOME"]
	if home == "" || s.User == "" {
		return nil
	}
	args := []string{"exec", "-u", "0", id, "sh", "-c", homeScript, "sh", s.User}
	for _, m := range s.Mounts {
		args = append(args, m.Dst)
	}
	if _, err := run(ctx, args...); err != nil {
		return fmt.Errorf("make the home dir %s in the container: %w", home, err)
	}
	return nil
}

// homesMade holds the IDs of the containers whose home makeHome made in
// this process, so that Ensure checks a container it reuses only once.
var homesMade sync.Map

// makeHomeOnce is makeHome, unless it already ran for container id.
func (s Spec) makeHomeOnce(ctx context.Context, run Runner, id string) error {
	if _, ok := homesMade.Load(id); ok {
		return nil
	}
	if err := s.makeHome(ctx, run, id); err != nil {
		return err
	}
	homesMade.Store(id, true)
	return nil
}

// Cleanup removes the task container of sandbox id (only atl's own, see
// Agent: one that merely has its name is left alone, and reported) and
// everything the task created through its gate (taskObjects): containers
// (with their anonymous volumes), the images it built, networks and
// volumes (the task container's relay volume among them, see RelayVolume).
// An image is never forced: one that a container still uses stays, with an
// error that names the containers. It keeps going on errors and returns
// them joined.
func Cleanup(ctx context.Context, run Runner, id string) error {
	var errs []error
	if c, err := Agent(ctx, run, id); err == nil {
		if _, err := run(ctx, "rm", "-f", c.ID); err != nil && !noSuch(err) {
			errs = append(errs, err)
		}
	} else if !noSuch(err) {
		errs = append(errs, err)
	}
	o, err := taskObjects(ctx, run, id)
	if err != nil {
		errs = append(errs, err)
	}
	remove := func(ids []string, args ...string) {
		if len(ids) > 0 {
			if _, err := run(ctx, append(args, ids...)...); err != nil {
				errs = append(errs, err)
			}
		}
	}
	remove(o.containers, "rm", "-f", "-v")
	for _, img := range o.images {
		if _, err := run(ctx, "image", "rm", img); err != nil && !noSuch(err) {
			if users := imageUsers(ctx, run, img); users != "" {
				err = fmt.Errorf("image %s is still used by %s", img, users)
			}
			errs = append(errs, err)
		}
	}
	remove(o.networks, "network", "rm")
	remove(o.volumes, "volume", "rm", "-f")
	return errors.Join(errs...)
}

// AnonymousVolumeLabel is the label docker (23 and later) gives the
// volumes it makes up for a container.
const AnonymousVolumeLabel = "com.docker.volume.anonymous"

// AnonymousVolume reports whether Docker made up volume name, with
// labels, for a container: it has AnonymousVolumeLabel, or its name is a
// full ID (docker before 23). A volume someone named is not one.
func AnonymousVolume(name string, labels map[string]string) bool {
	_, anon := labels[AnonymousVolumeLabel]
	return anon || fullID(name)
}

// RemoveVolumes removes, after Cleanup, the anonymous volumes of names (a
// task's volume ledger: the volumes the containers it created mounted)
// that are still there: Cleanup lists volumes by label, so an anonymous
// one whose container went earlier without -v stays. Each is inspected by
// name just before its removal, and removed only if Docker made its name
// up (AnonymousVolume) and it carries no LabelTask: a named volume is the
// user's or another task's, whoever mounted it, one with another
// sandbox's label is that sandbox's, and the task's own went with Cleanup.
// The removal is a plain docker volume rm, never -f: a volume a container
// uses is kept and returned in inUse. One that is gone is skipped. It
// keeps going past a failure; the failures are joined in err, one per
// volume. It stops when ctx ends.
func RemoveVolumes(ctx context.Context, run Runner, names []string) (inUse []string, err error) {
	var errs []error
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return inUse, errors.Join(append(errs, err)...)
		}
		out, err := run(ctx, "volume", "inspect", "--format", "{{json .Labels}}", name)
		if noSuch(err) {
			continue
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("volume %s: %w", name, err))
			continue
		}
		var labels map[string]string
		if err := json.Unmarshal([]byte(out), &labels); err != nil {
			errs = append(errs, fmt.Errorf("volume %s: docker volume inspect: unexpected answer %q", name, out))
			continue
		}
		if _, tagged := labels[LabelTask]; tagged || !AnonymousVolume(name, labels) {
			continue
		}
		_, err = run(ctx, "volume", "rm", name)
		switch {
		case noSuch(err):
		case IsInUse(err):
			inUse = append(inUse, name)
		case err != nil:
			errs = append(errs, fmt.Errorf("volume %s: %w", name, err))
		}
	}
	return inUse, errors.Join(errs...)
}

// Running returns the names of the running containers of sandbox id: its
// task container (by LabelAgent) and those it created through its gate
// (LabelTask).
func Running(ctx context.Context, run Runner, id string) ([]string, error) {
	var names []string
	for _, label := range []string{LabelAgent, LabelTask} {
		out, err := run(ctx, "ps", "--filter", "label="+label+"="+id, "--format", "{{.Names}}")
		if err != nil {
			return nil, err
		}
		names = append(names, strings.Fields(out)...)
	}
	return names, nil
}

// Tagged returns, by sandbox ID, what carries that sandbox's LabelTask on
// the Docker daemon, as counts by kind ("2 containers, 1 volume"): its
// containers, networks, volumes and images (an image built outside the
// task on one of its own carries the label too).
func Tagged(ctx context.Context, run Runner) (map[string]string, error) {
	filter, format := "label="+LabelTask, `{{.Label "`+LabelTask+`"}}`
	kinds := []struct {
		noun string
		list []string
	}{
		{"container", []string{"ps", "-a", "--filter", filter, "--format", format}},
		{"network", []string{"network", "ls", "--filter", filter, "--format", format}},
		{"volume", []string{"volume", "ls", "--filter", filter, "--format", format}},
		{"image", []string{"image", "ls", "-q", "--no-trunc", "--filter", filter}},
	}
	counts := map[string][]int{}
	for i, k := range kinds {
		out, err := run(ctx, k.list...)
		if err != nil {
			return nil, err
		}
		ids := strings.Fields(out)
		if k.noun == "image" && len(ids) > 0 {
			// An image is listed once per tag; its label is read by ID.
			slices.Sort(ids)
			args := append([]string{"image", "inspect", "--format", `{{index .Config.Labels "` + LabelTask + `"}}`}, slices.Compact(ids)...)
			if out, err = run(ctx, args...); err != nil {
				return nil, err
			}
			ids = strings.Fields(out)
		}
		for _, id := range ids {
			if counts[id] == nil {
				counts[id] = make([]int, len(kinds))
			}
			counts[id][i]++
		}
	}
	tagged := map[string]string{}
	for id, n := range counts {
		var parts []string
		for i, k := range kinds {
			switch {
			case n[i] == 1:
				parts = append(parts, "1 "+k.noun)
			case n[i] > 1:
				parts = append(parts, strconv.Itoa(n[i])+" "+k.noun+"s")
			}
		}
		tagged[id] = strings.Join(parts, ", ")
	}
	return tagged, nil
}

// objects are the Docker objects of a task that carry its label
// (LabelTask): what it created through its gate. Containers, networks and
// volumes are by ID, images as builtImages has them.
type objects struct {
	containers, images, networks, volumes []string
}

// taskObjects lists the objects of sandbox id. A kind that docker fails to
// list is left empty and the others are listed; the errors are joined.
func taskObjects(ctx context.Context, run Runner, id string) (objects, error) {
	var o objects
	var errs []error
	filter := "label=" + LabelTask + "=" + id
	for _, kind := range []struct {
		list []string
		to   *[]string
	}{
		{[]string{"ps", "-aq", "--filter", filter}, &o.containers},
		{[]string{"network", "ls", "-q", "--filter", filter}, &o.networks},
		{[]string{"volume", "ls", "-q", "--filter", filter}, &o.volumes},
	} {
		out, err := run(ctx, kind.list...)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		*kind.to = strings.Fields(out)
	}
	out, err := run(ctx, "image", "ls", "--no-trunc", "--filter", filter, "--format", "{{.ID}} {{.Repository}}:{{.Tag}}")
	if err != nil {
		errs = append(errs, err)
	} else {
		o.images = builtImages(out, ComposeProject(id))
	}
	return o, errors.Join(errs...)
}

// builtImages reads out, docker image ls's lines ("<ID> <repository>:<tag>")
// of the images that carry a task's label, and returns what to remove of
// them: each tag in the task's namespace ns that a build may make
// (buildRepo), and the ID of each image with no tag. A tag elsewhere is
// left: an image built outside the task on one of the task's has its label
// too. Removing a tag only untags an image that has another.
func builtImages(out, ns string) []string {
	var imgs []string
	for _, line := range strings.Split(out, "\n") {
		id, ref, _ := strings.Cut(line, " ")
		i := strings.LastIndexByte(ref, ':')
		if i < 0 {
			continue
		}
		switch repo, tag := ref[:i], ref[i+1:]; {
		case tag == "<none>":
			imgs = append(imgs, id)
		case buildRepo(ns, repo):
			imgs = append(imgs, ref)
		}
	}
	return imgs
}

// imageUsers names the containers made from image img or from an image
// built on it, each with its task if it has a task's label: "container
// web-1 (task shop-4a2f21), container db"; "" when docker names none.
func imageUsers(ctx context.Context, run Runner, img string) string {
	out, err := run(ctx, "ps", "-a", "--filter", "ancestor="+img, "--format", `{{.Names}} {{.Label "`+LabelTask+`"}}`)
	if err != nil {
		return ""
	}
	var users []string
	for _, line := range strings.Split(out, "\n") {
		name, task, _ := strings.Cut(line, " ")
		if name == "" {
			continue
		}
		if task != "" {
			name += " (task " + task + ")"
		}
		users = append(users, "container "+name)
	}
	return strings.Join(users, ", ")
}

// InstallBin copies the atl binary src to <runDir>/bin/atl unless that copy
// is already the same file (size and modification time). The copy replaces
// the old one atomically, so a running container sees the new binary too.
// Next to it go the links that make atl the copy relay's tools in the
// container (wl-copy, wl-paste: see CopyMain). The run dir is atl's: the
// task container has it read-only.
func InstallBin(src, runDir string) error {
	if err := installBin(src, runDir); err != nil {
		return err
	}
	for _, name := range copyTools {
		if err := linkAtl(filepath.Join(runDir, "bin", name)); err != nil {
			return err
		}
	}
	return nil
}

// linkSeq numbers linkAtl's temp links.
var linkSeq atomic.Int64

// linkAtl makes path a symlink to atl in its own directory, replacing
// whatever is there atomically, unless it is one already. Its temp link
// is its own (by process and call): launches in one task may run at once.
func linkAtl(path string) error {
	if target, err := os.Readlink(path); err == nil && target == "atl" {
		return nil
	}
	tmp := fmt.Sprintf("%s.%d.%d.tmp", path, os.Getpid(), linkSeq.Add(1))
	os.Remove(tmp) // left by a crashed process that had this pid
	if err := os.Symlink("atl", tmp); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

func installBin(src, runDir string) error {
	dst := filepath.Join(runDir, "bin", "atl")
	sfi, err := os.Stat(src)
	if err != nil {
		return err
	}
	if dfi, err := os.Stat(dst); err == nil && dfi.Size() == sfi.Size() && dfi.ModTime().Equal(sfi.ModTime()) {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	if err := atomicfile.WriteFrom(dst, in, 0o755); err != nil {
		return err
	}
	// src's times, set after the rename: a crash in between only costs the
	// next launch another copy.
	return os.Chtimes(dst, sfi.ModTime(), sfi.ModTime())
}
