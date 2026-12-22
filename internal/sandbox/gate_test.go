package sandbox

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// daemon is a fake Docker daemon on a unix socket. It knows a few objects,
// finds them as dockerd does (full ID, then name, then unique ID prefix;
// volumes by name only) and records what reaches it.
type daemon struct {
	mu       sync.Mutex
	requests []string          // "METHOD path?query"
	bodies   map[string]string // last body per "METHOD path"
	objects  []*object
	execIn   []string        // IDs of the containers execs were created in
	execs    int             // execs created: the next one is new<execs+1>
	execGone map[string]bool // execs the daemon has forgotten: their inspect is a 404
	// onInspect, if set, runs before an inspect of an object is answered.
	onInspect func(kind, ref string)
	// volumesMissing are the volumes a container create named by name that
	// did not exist when the create reached the daemon (which would create
	// them itself, without the task's label).
	volumesMissing []string
	// attached are the daemon's ends of attach streams, in the order they
	// came: a quiet container, until the test writes to one or closes it.
	attached []net.Conn
	// onBuild are the ONBUILD triggers of images, by ID.
	onBuild map[string][]string
	// created are the inspect fields (Image, Config.Image, Mounts) of the
	// containers created through the daemon, by ID; pulls and creates
	// count what was pulled and created, for new IDs.
	created        map[string]map[string]any
	pulls, creates int
	// pullHold, if set, holds a pull after its first progress line until
	// it is closed; imageHold an image inspect.
	pullHold, imageHold chan struct{}
	// api is the API version /version tells ("" → 1.51, Docker 28's).
	api string
}

type object struct {
	kind, id, name string
	labels         map[string]string
}

const testID = "task-abc123"

// IDs of the fake daemon's objects.
const (
	mineID    = "1111111111111111111111111111111111111111111111111111111111111111"
	agentID   = "2222222222222222222222222222222222222222222222222222222222222222"
	otherID   = "3333333333333333333333333333333333333333333333333333333333333333"
	hostID    = "abcd999999999999999999999999999999999999999999999999999999999999" // the box, say
	mynetID   = "4444444444444444444444444444444444444444444444444444444444444444"
	hostnetID = "abcd555555555555555555555555555555555555555555555555555555555555"
)

func newDaemon(t *testing.T) (*daemon, string) {
	t.Helper()
	d := &daemon{bodies: map[string]string{}, execGone: map[string]bool{}, objects: []*object{
		{"containers", mineID, "mine", map[string]string{LabelTask: testID}},
		{"containers", agentID, "agent", map[string]string{LabelAgent: testID}},
		{"containers", otherID, "other", map[string]string{LabelTask: "someone-else"}},
		{"containers", hostID, "host", map[string]string{}},
		{"networks", mynetID, "mynet", map[string]string{LabelTask: testID}},
		{"networks", hostnetID, "hostnet", map[string]string{}},
		{"volumes", "myvol", "myvol", map[string]string{LabelTask: testID}},
		{"volumes", "hostvol", "hostvol", map[string]string{}},
		// Images by name (tag included).
		{"images", "sha256:a1", "localstack/localstack:4", map[string]string{}},
		{"images", "sha256:a2", "atelier-task", map[string]string{}},
		{"images", "sha256:a3", "ghcr.io/you/tool:1", map[string]string{}},
		{"images", "sha256:a4", "other-tool", map[string]string{LabelTask: "someone-else"}},
		{"images", "sha256:a5", "my-tool:dev", map[string]string{LabelTask: testID}},
	}}
	sock := filepath.Join(t.TempDir(), "daemon.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: d}
	go srv.Serve(l)
	t.Cleanup(func() {
		srv.Close()
		d.mu.Lock()
		defer d.mu.Unlock()
		for _, conn := range d.attached {
			conn.Close()
		}
	})
	return d, sock
}

func (d *daemon) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	d.mu.Lock()
	uri := r.URL.Path
	if r.URL.RawQuery != "" {
		q, _ := url.QueryUnescape(r.URL.RawQuery)
		uri += "?" + q
	}
	d.requests = append(d.requests, r.Method+" "+uri)
	d.bodies[r.Method+" "+r.URL.Path] = string(body)
	d.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	if p := versionPrefix.ReplaceAllString(r.URL.Path, ""); r.Method == "GET" && strings.HasPrefix(p, "/images/") && strings.HasSuffix(p, "/json") {
		// An image inspect: by name as dockerd reads it.
		d.mu.Lock()
		hold := d.imageHold
		d.mu.Unlock()
		if hold != nil {
			select {
			case <-hold:
			case <-r.Context().Done():
				return
			}
		}
		if o := d.findImage(strings.TrimSuffix(strings.TrimPrefix(p, "/images/"), "/json")); o != nil {
			json.NewEncoder(w).Encode(map[string]any{"Id": o.id, "Config": map[string]any{"Labels": o.labels, "OnBuild": d.triggers(o.id)}})
		} else {
			w.WriteHeader(http.StatusNotFound)
			io.WriteString(w, `{"message":"no such image"}`)
		}
		return
	}
	parts := strings.Split(strings.Trim(versionPrefix.ReplaceAllString(r.URL.Path, ""), "/"), "/")
	var obj *object
	if len(parts) >= 2 && oneOf(parts[0], "containers", "networks", "volumes") && !oneOf(parts[1], "json", "create", "prune") {
		if obj = d.find(parts[0], parts[1]); obj == nil {
			w.WriteHeader(http.StatusNotFound)
			io.WriteString(w, `{"message":"no such object"}`)
			return
		}
	}
	inspect := r.Method == "GET" && (len(parts) == 2 && parts[0] != "containers" || len(parts) == 3 && parts[0] == "containers" && parts[2] == "json")
	d.mu.Lock()
	onInspect := d.onInspect
	d.mu.Unlock()
	if inspect && obj != nil && onInspect != nil {
		onInspect(parts[0], parts[1])
	}
	if r.Method == "POST" && len(parts) == 2 && parts[0] == "containers" && parts[1] == "create" {
		d.noteMissingVolumes(body)
	}
	switch {
	case inspect && obj != nil:
		out := map[string]any{"Labels": obj.labels, "Config": map[string]any{"Labels": obj.labels}, "Name": obj.name}
		if obj.kind != "volumes" {
			out["Id"] = obj.id
		}
		if obj.kind == "containers" {
			out["Name"] = "/" + obj.name
			d.mu.Lock()
			for k, v := range d.created[obj.id] {
				if k == "Config.Image" {
					out["Config"].(map[string]any)["Image"] = v
				} else {
					out[k] = v
				}
			}
			d.mu.Unlock()
		}
		if obj.kind == "networks" {
			out["Containers"] = map[string]any{"c1": map[string]any{"Name": "agent"}, "c2": map[string]any{"Name": "db"}}
		}
		json.NewEncoder(w).Encode(out)
	case r.Method == "POST" && len(parts) == 3 && parts[2] == "rename" && obj != nil:
		d.mu.Lock()
		obj.name = r.URL.Query().Get("name")
		d.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	case r.Method == "DELETE" && len(parts) == 2 && obj != nil:
		d.mu.Lock()
		for i, o := range d.objects {
			if o == obj {
				d.objects = append(d.objects[:i], d.objects[i+1:]...)
				break
			}
		}
		d.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	case r.Method == "POST" && len(parts) == 3 && parts[2] == "exec" && obj != nil:
		d.mu.Lock()
		d.execIn = append(d.execIn, obj.id)
		d.execs++
		id := fmt.Sprintf("new%d", d.execs)
		d.mu.Unlock()
		w.WriteHeader(http.StatusCreated)
		fmt.Fprintf(w, `{"Id":%q}`, id)
	case r.Method == "GET" && len(parts) == 3 && parts[0] == "exec" && parts[2] == "json":
		d.mu.Lock()
		gone := d.execGone[parts[1]]
		d.mu.Unlock()
		if gone {
			w.WriteHeader(http.StatusNotFound)
			io.WriteString(w, `{"message":"no such exec"}`)
			return
		}
		io.WriteString(w, `{}`)
	case r.Method == "POST" && len(parts) == 3 && parts[2] == "attach" && obj != nil:
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		d.mu.Lock()
		d.attached = append(d.attached, conn)
		d.mu.Unlock()
		io.WriteString(conn, "HTTP/1.1 101 UPGRADED\r\nContent-Type: application/vnd.docker.raw-stream\r\n"+
			"Connection: Upgrade\r\nUpgrade: tcp\r\n\r\n")
	case r.Method == "GET" && len(parts) == 1 && parts[0] == "version":
		d.mu.Lock()
		api := cmp.Or(d.api, "1.51")
		d.mu.Unlock()
		fmt.Fprintf(w, `{"Os":"linux","Arch":"amd64","ApiVersion":%q}`, api)
	case r.Method == "POST" && len(parts) == 2 && parts[0] == "images" && parts[1] == "create":
		d.pull(w, r)
	case r.Method == "POST" && len(parts) == 2 && parts[0] == "containers" && parts[1] == "create":
		d.create(w, body)
	case r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/create"):
		w.WriteHeader(http.StatusCreated)
		io.WriteString(w, `{"Id":"new1"}`)
	default:
		io.WriteString(w, `{}`)
	}
}

// pull answers an image pull as dockerd does: 200 and a stream of progress
// lines, an error in the stream for a pull that fails under way ("broken"
// in the name, even of an image the daemon has), 404 before the stream for
// an image the registry does not have ("missing" in the name). A pull of
// an image the daemon does not have makes one.
func (d *daemon) pull(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	name := q.Get("fromImage")
	if tag := q.Get("tag"); tag != "" {
		if strings.HasPrefix(tag, "sha256:") {
			name += "@" + tag
		} else {
			name += ":" + tag
		}
	}
	if strings.Contains(name, "missing") {
		w.WriteHeader(http.StatusNotFound)
		io.WriteString(w, `{"message":"manifest unknown"}`)
		return
	}
	io.WriteString(w, `{"status":"Pulling from `+name+`"}`+"\n")
	w.(http.Flusher).Flush()
	d.mu.Lock()
	hold := d.pullHold
	d.mu.Unlock()
	if hold != nil {
		select {
		case <-hold:
		case <-r.Context().Done():
			return
		}
	}
	if strings.Contains(name, "broken") {
		// The error key split between two writes, as a stream may cut it.
		io.WriteString(w, `{"errorDe`)
		w.(http.Flusher).Flush()
		io.WriteString(w, `tail":{"message":"unexpected EOF"}}`+"\n")
		return
	}
	if d.findImage(name) == nil {
		d.mu.Lock()
		d.pulls++
		d.objects = append(d.objects, &object{"images", fmt.Sprintf("sha256:p%d", d.pulls), name, map[string]string{}})
		d.mu.Unlock()
	}
	io.WriteString(w, `{"status":"Downloaded newer image for `+name+`"}`+"\n")
}

// create answers a container create as dockerd does: the new container's
// ID, which its inspect then knows with its image (by name or ID prefix;
// "missing:1" is none, a 404) and its mounts: a bind, or a volume (named,
// or anonymous: a Mounts volume without a Source, or one of Volumes).
func (d *daemon) create(w http.ResponseWriter, body []byte) {
	var c struct {
		Image      string
		Labels     map[string]string
		Volumes    map[string]any
		HostConfig struct {
			Binds  []string
			Mounts []struct{ Type, Source, Target string }
		}
	}
	json.Unmarshal(body, &c)
	if c.Image == "missing:1" {
		w.WriteHeader(http.StatusNotFound)
		io.WriteString(w, `{"message":"No such image: missing:1"}`)
		return
	}
	imageID := ""
	if o := d.findImage(c.Image); o != nil {
		imageID = o.id
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, o := range d.objects {
		if p := strings.TrimPrefix(c.Image, "sha256:"); imageID == "" && p != "" && o.kind == "images" && strings.HasPrefix(strings.TrimPrefix(o.id, "sha256:"), p) {
			imageID = o.id
		}
	}
	d.creates++
	id := fmt.Sprintf("c%063d", d.creates)
	var mounts []any
	anon := func(dst string) {
		mounts = append(mounts, map[string]any{"Type": "volume", "Name": fmt.Sprintf("anon%d-%d", d.creates, len(mounts)), "Destination": dst})
	}
	for _, b := range c.HostConfig.Binds {
		src, dst, _ := strings.Cut(b, ":")
		if strings.HasPrefix(src, "/") {
			mounts = append(mounts, map[string]any{"Type": "bind", "Source": src, "Destination": dst})
		} else {
			mounts = append(mounts, map[string]any{"Type": "volume", "Name": src, "Destination": dst})
		}
	}
	for _, m := range c.HostConfig.Mounts {
		switch {
		case m.Type == "volume" && m.Source == "":
			anon(m.Target)
		case m.Type == "volume":
			mounts = append(mounts, map[string]any{"Type": "volume", "Name": m.Source, "Destination": m.Target})
		default:
			mounts = append(mounts, map[string]any{"Type": m.Type, "Source": m.Source, "Destination": m.Target})
		}
	}
	for _, dst := range slices.Sorted(maps.Keys(c.Volumes)) {
		anon(dst)
	}
	d.objects = append(d.objects, &object{"containers", id, fmt.Sprintf("created%d", d.creates), c.Labels})
	if d.created == nil {
		d.created = map[string]map[string]any{}
	}
	d.created[id] = map[string]any{"Image": imageID, "Config.Image": c.Image, "Mounts": mounts}
	w.WriteHeader(http.StatusCreated)
	fmt.Fprintf(w, `{"Id":%q,"Warnings":[]}`, id)
}

// noteMissingVolumes records the volumes a container create names (in
// Binds or Mounts) that do not exist.
func (d *daemon) noteMissingVolumes(body []byte) {
	var create struct {
		HostConfig struct {
			Binds  []string
			Mounts []struct{ Type, Source string }
		}
	}
	if json.Unmarshal(body, &create) != nil {
		return
	}
	var names []string
	for _, b := range create.HostConfig.Binds {
		if src, _, _ := strings.Cut(b, ":"); !strings.HasPrefix(src, "/") {
			names = append(names, src)
		}
	}
	for _, m := range create.HostConfig.Mounts {
		if m.Type == "volume" && m.Source != "" {
			names = append(names, m.Source)
		}
	}
	for _, name := range names {
		if d.find("volumes", name) == nil {
			d.mu.Lock()
			d.volumesMissing = append(d.volumesMissing, name)
			d.mu.Unlock()
		}
	}
}

// findImage looks an image up by its name, read as dockerd reads it
// (latest when no tag).
func (d *daemon) findImage(ref string) *object {
	norm := func(s string) string {
		r, err := parseImageRef(s)
		if err != nil {
			return "invalid " + s
		}
		if r.tag == "" && r.digest == "" {
			r.tag = "latest"
		}
		return r.String()
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, o := range d.objects {
		if o.kind == "images" && norm(o.name) == norm(ref) {
			return o
		}
	}
	return nil
}

// find looks an object up as dockerd does: by full ID, then by name, then
// by a unique ID prefix; a volume by its name only.
func (d *daemon) find(kind, ref string) *object {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, o := range d.objects {
		if o.kind == kind && o.id == ref {
			return o
		}
	}
	for _, o := range d.objects {
		if o.kind == kind && o.name == ref {
			return o
		}
	}
	if kind == "volumes" {
		return nil
	}
	var hit *object
	for _, o := range d.objects {
		if o.kind == kind && strings.HasPrefix(o.id, ref) {
			if hit != nil {
				return nil
			}
			hit = o
		}
	}
	return hit
}

func (d *daemon) saw(prefix string) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	for i := len(d.requests) - 1; i >= 0; i-- {
		if strings.HasPrefix(d.requests[i], prefix) {
			return d.requests[i]
		}
	}
	return ""
}

func (d *daemon) body(key string) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.bodies[key]
}

type gateClient struct {
	t    *testing.T
	http *http.Client
	root string
	d    *daemon
	sock string // the gate's
	g    *Gate
}

// newGate serves a Gate for task testID in front of a fake daemon.
func newGate(t *testing.T) *gateClient { return newGateWith(t, nil) }

// newGateWith is newGate with setup run on the Gate before it serves.
func newGateWith(t *testing.T, setup func(*Gate)) *gateClient {
	t.Helper()
	d, upstream := newDaemon(t)
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// The task's own container is the daemon's "agent" (atl names it
	// atl-<id>, see ContainerName).
	g := &Gate{ID: testID, Root: root, SocketHost: "/host/run/docker.sock", Agent: "agent", Upstream: upstream}
	g.HostRoutes = func() ([]netip.Prefix, error) { return nil, nil } // not the routes of the machine the tests run on
	if setup != nil {
		setup(g)
	}
	sock := filepath.Join(t.TempDir(), "gate.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: g}
	go srv.Serve(l)
	t.Cleanup(func() { srv.Close(); g.stopLedger() })
	client := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", sock)
	}}}
	return &gateClient{t: t, http: client, root: root, d: d, sock: sock, g: g}
}

// do sends a request through the gate and returns the status and body.
func (c *gateClient) do(method, uri, body string) (int, string) {
	c.t.Helper()
	req, err := http.NewRequest(method, "http://gate"+uri, strings.NewReader(body))
	if err != nil {
		c.t.Fatal(err)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(out)
}

func TestGateRefusesHostReachingContainers(t *testing.T) {
	eachLedger(t, gateRefusesHostReachingContainers)
}

func gateRefusesHostReachingContainers(t *testing.T, ledger func(*Gate)) {
	c := newGateWith(t, ledger)
	outside := t.TempDir()
	if err := os.Symlink("/", filepath.Join(c.root, "rootlink")); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"host root bind":       `{"HostConfig":{"Binds":["/:/host"]}}`,
		"bind of four parts":   `{"HostConfig":{"Binds":["` + c.root + `:/x:ro:extra"]}}`,
		"bind not a string":    `{"HostConfig":{"Binds":[{"Source":"/"}]}}`,
		"bind option":          `{"HostConfig":{"Binds":["` + c.root + `:/x:ro,rbind"]}}`,
		"mount not an object":  `{"HostConfig":{"Mounts":["/:/host"]}}`,
		"mount type npipe":     `{"HostConfig":{"Mounts":[{"Type":"npipe","Source":"/","Target":"/h"}]}}`,
		"mount without type":   `{"HostConfig":{"Mounts":[{"Source":"/","Target":"/h"}]}}`,
		"relative mount":       `{"HostConfig":{"Mounts":[{"Type":"bind","Source":"rootlink","Target":"/h"}]}}`,
		"volume of a host dir": `{"HostConfig":{"Mounts":[{"Type":"volume","Source":"/etc","Target":"/h"}]}}`,
		"volumes from nothing": `{"HostConfig":{"VolumesFrom":[7]}}`,
		"bind outside":         `{"HostConfig":{"Binds":["` + outside + `:/x:ro"]}}`,
		"bind via dotdot":      `{"HostConfig":{"Binds":["` + c.root + `/../x:/x"]}}`,
		"bind via symlink":     `{"HostConfig":{"Binds":["` + c.root + `/rootlink/etc:/x"]}}`,
		"shared propagation":   `{"HostConfig":{"Binds":["` + c.root + `:/x:rshared"]}}`,
		"mount outside":        `{"HostConfig":{"Mounts":[{"Type":"bind","Source":"/etc","Target":"/e"}]}}`,
		"mount propagation":    `{"HostConfig":{"Mounts":[{"Type":"bind","Source":"` + c.root + `","Target":"/e","BindOptions":{"Propagation":"shared"}}]}}`,
		"volume driver opts":   `{"HostConfig":{"Mounts":[{"Type":"volume","Source":"myvol","Target":"/e","VolumeOptions":{"DriverConfig":{"Options":{"device":"/"}}}}]}}`,
		"another's volume":     `{"HostConfig":{"Binds":["hostvol:/data"]}}`,
		"privileged":           `{"HostConfig":{"Privileged":true}}`,
		"host pid":             `{"HostConfig":{"PidMode":"host"}}`,
		"host network":         `{"HostConfig":{"NetworkMode":"host"}}`,
		"host ipc":             `{"HostConfig":{"IpcMode":"host"}}`,
		"host userns":          `{"HostConfig":{"UsernsMode":"host"}}`,
		"host cgroupns":        `{"HostConfig":{"CgroupnsMode":"host"}}`,
		"cap add":              `{"HostConfig":{"CapAdd":["SYS_ADMIN"]}}`,
		"device":               `{"HostConfig":{"Devices":[{"PathOnHost":"/dev/kvm"}]}}`,
		"security opt":         `{"HostConfig":{"SecurityOpt":["seccomp=unconfined"]}}`,
		"unmasked paths":       `{"HostConfig":{"MaskedPaths":[]}}`,
		"runtime":              `{"HostConfig":{"Runtime":"other"}}`,
		"sysctls":              `{"HostConfig":{"Sysctls":{"kernel.x":"1"}}}`,
		"empty sysctl":         `{"HostConfig":{"Sysctls":{"net.ipv4.ip_unprivileged_port_start":""}}}`,
		"shim group":           `{"HostConfig":{"Annotations":{"io.containerd.runc.v2.group":""}}}`,
		"empty storage opt":    `{"HostConfig":{"StorageOpt":{"size":""}}}`,
		"empty volume opt":     `{"HostConfig":{"Mounts":[{"Type":"volume","Source":"myvol","Target":"/e","VolumeOptions":{"DriverConfig":{"Options":{"type":""}}}}]}}`,
		"top-level sysctl":     `{"Image":"x","Sysctls":{"net.ipv4.ip_unprivileged_port_start":""}}`,
		"unknown setting":      `{"HostConfig":{"FutureHostThing":"x"}}`,
		"another's network":    `{"HostConfig":{"NetworkMode":"hostnet"}}`,
		"another's endpoint":   `{"NetworkingConfig":{"EndpointsConfig":{"hostnet":{}}}}`,
		"another's netns":      `{"HostConfig":{"NetworkMode":"container:other"}}`,
		"another's volumes":    `{"HostConfig":{"VolumesFrom":["other"]}}`,
		"own container's vols": `{"HostConfig":{"VolumesFrom":["agent"]}}`,
		"another's by prefix":  `{"HostConfig":{"NetworkMode":"container:abcd"}}`,
		"another's endpoint ID": `{"HostConfig":{"NetworkMode":"bridge"},` +
			`"NetworkingConfig":{"EndpointsConfig":{"hostnet":{"NetworkID":"` + mynetID + `"}}}}`,
		"syslog log driver": `{"HostConfig":{"LogConfig":{"Type":"syslog","Config":{"syslog-address":"tcp://127.0.0.1:22"}}}}`,
		"gelf log driver":   `{"HostConfig":{"LogConfig":{"Type":"gelf","Config":{"gelf-address":"udp://127.0.0.1:1"}}}}`,
		// Docker 24 and older read HostConfig settings at the top level
		// (all of them without a HostConfig, some besides one).
		"top-level privileged": `{"Image":"x","Privileged":true}`,
		"top-level bind":       `{"Image":"x","Binds":["/:/host"]}`,
		"top-level unmasked":   `{"Image":"x","maskedpaths":[]}`,
		"top-level driver":     `{"Image":"x","HostConfig":{},"VolumeDriver":"evil"}`,
		// A checked setting of another type than the gate reads is refused,
		// not passed on unread.
		"host config list":  `{"Image":"x","HostConfig":[{"Privileged":true}]}`,
		"networking string": `{"Image":"x","NetworkingConfig":"hostnet"}`,
		"binds string":      `{"HostConfig":{"Binds":"/:/host"}}`,
		"mounts object":     `{"HostConfig":{"Mounts":{"Type":"bind","Source":"/","Target":"/h"}}}`,
		"mount source list": `{"HostConfig":{"Mounts":[{"Type":"volume","Source":["hostvol"],"Target":"/h"}]}}`,
		"bind opts string":  `{"HostConfig":{"Mounts":[{"Type":"bind","Source":"` + c.root + `","Target":"/h","BindOptions":"rshared"}]}}`,
		"propagation list":  `{"HostConfig":{"Mounts":[{"Type":"bind","Source":"` + c.root + `","Target":"/h","BindOptions":{"Propagation":["shared"]}}]}}`,
		"volume opts list":  `{"HostConfig":{"Mounts":[{"Type":"volume","Source":"myvol","Target":"/h","VolumeOptions":[{"DriverConfig":{"Name":"x"}}]}]}}`,
		"volumes from str":  `{"HostConfig":{"VolumesFrom":"other"}}`,
		"volumes from num":  `{"HostConfig":{"VolumesFrom":[5]}}`,
		"log config string": `{"HostConfig":{"LogConfig":"syslog"}}`,
		"log type list":     `{"HostConfig":{"LogConfig":{"Type":["syslog"]}}}`,
		"ipc mode list":     `{"HostConfig":{"IpcMode":["host"]}}`,
		"cgroupns list":     `{"HostConfig":{"CgroupnsMode":["host"]}}`,
		"network mode list": `{"HostConfig":{"NetworkMode":["host"]}}`,
	} {
		status, out := c.do("POST", "/v1.45/containers/create", body)
		if status != http.StatusForbidden || !strings.Contains(out, "atelier gate:") {
			t.Errorf("%s: status %d, body %s; want a refusal", name, status, out)
		}
	}
	if got := c.d.saw("POST /v1.45/containers/create"); got != "" {
		t.Errorf("a refused create reached the daemon: %s", got)
	}
}

// TestGateMountSourceSymlinks: the daemon gets a mount source of the task
// dir with its symlinks resolved, also through a chain of them, and only
// its missing part as it is; a source with a symlink to nothing in it,
// which a daemon in a VM would resolve there (to the VM's root, its Docker
// socket), is refused, as a bind and as a mount.
func TestGateMountSourceSymlinks(t *testing.T) {
	c := newGate(t)
	sub := filepath.Join(c.root, "sub")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, target := range map[string]string{
		"abs":      sub,
		"rel":      "sub",
		"chain":    "rel",
		"toroot":   "/nonexistent-atl-test/root", // as /proc/1/root on a Mac
		"tosock":   "/nonexistent-atl-test/docker.sock",
		"tomissin": "sub/missing",
		"tolink":   "toroot",
		"sub/back": "../tosock",
	} {
		if err := os.Symlink(target, filepath.Join(c.root, name)); err != nil {
			t.Fatal(err)
		}
	}
	create := func(binds, mounts string) (int, string, string) {
		t.Helper()
		c.d.mu.Lock()
		delete(c.d.bodies, "POST /v1.45/containers/create")
		c.d.mu.Unlock()
		status, out := c.do("POST", "/v1.45/containers/create", `{"HostConfig":{"Binds":[`+binds+`],"Mounts":[`+mounts+`]}}`)
		return status, out, c.d.body("POST /v1.45/containers/create")
	}
	for src, want := range map[string]string{
		c.root + "/sub":               sub,
		c.root + "/abs":               sub,
		c.root + "/rel":               sub,
		c.root + "/chain":             sub,
		c.root + "/chain/new/dir":     sub + "/new/dir",
		c.root + "/missing/dir":       c.root + "/missing/dir",
		c.root + "/sub/../abs/x/../y": sub + "/y",
	} {
		status, out, sent := create(`"`+src+`:/x"`, `{"Type":"bind","Source":"`+src+`","Target":"/y"}`)
		if status != http.StatusCreated || !strings.Contains(sent, `"`+want+`:/x"`) || !strings.Contains(sent, `"Source":"`+want+`"`) {
			t.Errorf("%s: status %d %s, daemon got %s; want %s", src, status, out, sent, want)
		}
	}
	for _, src := range []string{
		c.root + "/toroot", c.root + "/toroot/etc", c.root + "/tosock", c.root + "/tomissin",
		c.root + "/tolink", c.root + "/chain/back", c.root + "/abs/back/x",
	} {
		for _, req := range [][2]string{{`"` + src + `:/x"`, ``}, {``, `{"Type":"bind","Source":"` + src + `","Target":"/x"}`}} {
			status, out, sent := create(req[0], req[1])
			if status != http.StatusForbidden || !strings.Contains(out, "is a symlink to nothing") || sent != "" {
				t.Errorf("%s %s: status %d %s, daemon got %s; want a refusal", req[0], req[1], status, out, sent)
			}
		}
	}

	// A resolved path the daemon would read as another one.
	refused := func(binds, mounts, why string) {
		t.Helper()
		status, out, sent := create(binds, mounts)
		if status != http.StatusForbidden || !strings.Contains(out, why) || sent != "" {
			t.Errorf("%s %s: status %d %s, daemon got %s; want a refusal", binds, mounts, status, out, sent)
		}
	}
	colon := filepath.Join(c.root, "a:", "b")
	if err := os.MkdirAll(colon, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("a:/b", filepath.Join(c.root, "tocolon")); err != nil {
		t.Fatal(err)
	}
	refused(`"`+c.root+`/tocolon:/x"`, ``, "a path with a colon")
	refused(`"`+c.root+`/tocolon:rw"`, ``, "a path with a colon")
	status, out, sent := create(``, `{"Type":"bind","Source":"`+c.root+`/tocolon","Target":"/x"}`)
	if status != http.StatusCreated || !strings.Contains(sent, `"Source":"`+colon+`"`) {
		t.Errorf("mount of a path with a colon: status %d %s, daemon got %s; want %s", status, out, sent, colon)
	}
	if err := os.Mkdir(filepath.Join(c.root, "a\xff"), 0o755); err != nil {
		t.Skipf("no file names that are not UTF-8 here: %v", err)
	}
	if err := os.Symlink("a\xff", filepath.Join(c.root, "tobytes")); err != nil {
		t.Fatal(err)
	}
	refused(`"`+c.root+`/tobytes:/x"`, ``, "not UTF-8")
	refused(``, `{"Type":"bind","Source":"`+c.root+`/tobytes","Target":"/x"}`, "not UTF-8")
}

func TestGateForwardsTaskContainers(t *testing.T) { eachLedger(t, gateForwardsTaskContainers) }

func gateForwardsTaskContainers(t *testing.T, ledger func(*Gate)) {
	c := newGateWith(t, ledger)
	work := filepath.Join(c.root, "repo")
	if err := os.Mkdir(work, 0o755); err != nil {
		t.Fatal(err)
	}
	body := `{"Image":"postgres","Labels":{"mine":"1","atelier.agent":"` + testID + `"},"HostConfig":{
		"Binds":["` + work + `:/app:ro","` + c.root + `/new/dir:/n","myvol:/data","/var/run/docker.sock:/var/run/docker.sock","` + InSocket + `:/r.sock"],
		"Mounts":[{"Type":"bind","Source":"` + work + `","Target":"/m"},{"Type":"tmpfs","Target":"/t"},{"Type":"bind","Source":"` + InSocket + `","Target":"/var/run/docker.sock"}],
		"NetworkMode":"mynet","Memory":9007199254740993,"MemorySwappiness":-1,"Privileged":false,"CapAdd":[],
		"PortBindings":{"5432/tcp":[{"HostPort":"5732"}]},"RestartPolicy":{"Name":"no"},"MaskedPaths":null,
		"VolumesFrom":["mine:ro"],"LogConfig":{"Type":"json-file","Config":{"max-size":"1m"}}},
		"NetworkingConfig":{"EndpointsConfig":{"mynet":{"NetworkID":"hostnet","Aliases":["db"]}}}}`
	status, out := c.do("POST", "/v1.45/containers/create?name=db", body)
	if status != http.StatusCreated {
		t.Fatalf("create: status %d: %s", status, out)
	}
	var got struct {
		Labels     map[string]string
		HostConfig struct {
			Binds       []string
			Mounts      []struct{ Source string }
			Memory      json.Number
			NetworkMode string
			VolumesFrom []string
		}
		NetworkingConfig struct {
			EndpointsConfig map[string]struct {
				NetworkID string
				Aliases   []string
			}
		}
	}
	if err := json.Unmarshal([]byte(c.d.body("POST /v1.45/containers/create")), &got); err != nil {
		t.Fatal(err)
	}
	if got.Labels[LabelTask] != testID || got.Labels["mine"] != "1" {
		t.Errorf("labels = %v, want the task label added and others kept", got.Labels)
	}
	if _, ok := got.Labels[LabelAgent]; ok {
		t.Error("a task could label a container as its own container")
	}
	// The Docker socket and the task's $DOCKER_HOST (testcontainers mounts
	// it into Ryuk) become the gate's.
	want := []string{work + ":/app:ro", c.root + "/new/dir:/n", "myvol:/data", "/host/run/docker.sock:/var/run/docker.sock", "/host/run/docker.sock:/r.sock"}
	if strings.Join(got.HostConfig.Binds, " ") != strings.Join(want, " ") {
		t.Errorf("binds = %q, want %q (the Docker socket becomes the gate's)", got.HostConfig.Binds, want)
	}
	if m := got.HostConfig.Mounts; len(m) != 3 || m[0].Source != work || m[2].Source != "/host/run/docker.sock" {
		t.Errorf("mounts = %+v, want the $DOCKER_HOST bind's source to be the gate's socket", m)
	}
	if got.HostConfig.Memory.String() != "9007199254740993" {
		t.Errorf("a 64-bit number was changed on the way: %s", got.HostConfig.Memory)
	}
	// Containers and networks go to the daemon by the IDs the checks found,
	// the endpoint's NetworkID (which the daemon prefers) included.
	if got.HostConfig.NetworkMode != mynetID || !slices.Equal(got.HostConfig.VolumesFrom, []string{mineID + ":ro"}) {
		t.Errorf("network mode %q, volumes from %q; want them by ID", got.HostConfig.NetworkMode, got.HostConfig.VolumesFrom)
	}
	if ep, ok := got.NetworkingConfig.EndpointsConfig[mynetID]; !ok || ep.NetworkID != mynetID || len(got.NetworkingConfig.EndpointsConfig) != 1 ||
		!slices.Equal(ep.Aliases, []string{"db"}) {
		t.Errorf("endpoints = %+v; want mynet's by its ID, with its NetworkID and aliases", got.NetworkingConfig.EndpointsConfig)
	}
	if status, out := c.do("POST", "/containers/create", `{"HostConfig":{"NetworkMode":"container:agent"}}`); status != http.StatusCreated {
		t.Fatalf("create in the own container's network: %d %s", status, out)
	}
	if b := c.d.body("POST /containers/create"); !strings.Contains(b, `"NetworkMode":"container:`+agentID+`"`) {
		t.Errorf("create body = %s; want the network mode by the container's ID", b)
	}

	// A volume named in a mount that does not exist yet is created with the label.
	if status, out := c.do("POST", "/containers/create", `{"HostConfig":{"Binds":["atl_abc123_fresh:/data"]}}`); status != http.StatusCreated {
		t.Fatalf("create with a new volume: %d %s", status, out)
	}
	if b := c.d.body("POST /volumes/create"); !strings.Contains(b, `"atelier.task":"`+testID+`"`) || !strings.Contains(b, `"atl_abc123_fresh"`) {
		t.Errorf("volume create body = %s", b)
	}
}

func TestGateOwnership(t *testing.T) {
	c := newGate(t)
	for _, tc := range []struct {
		method, uri string
		want        int
	}{
		{"GET", "/containers/mine/json", 200},
		{"POST", "/containers/mine/stop", 200},
		{"GET", "/containers/missing/json", 404}, // the daemon's own status
		{"GET", "/containers/other/json", 403},
		{"GET", "/containers/host/json", 403},
		{"POST", "/containers/host/stop", 403},
		{"DELETE", "/containers/other", 403},
		{"POST", "/containers/other/exec", 403},
		// The task's own container: look and exec, but not stop or remove.
		{"GET", "/containers/agent/json", 200},
		{"GET", "/containers/agent/archive", 200},
		{"POST", "/containers/agent/exec", 201},
		{"POST", "/containers/agent/stop", 403},
		{"POST", "/containers/agent/kill", 403},
		{"POST", "/containers/agent/rename", 403},
		{"DELETE", "/containers/agent", 403},
		{"GET", "/networks/mynet", 200},
		{"GET", "/networks/hostnet", 403},
		{"DELETE", "/networks/hostnet", 403},
		{"GET", "/volumes/myvol", 200},
		{"DELETE", "/volumes/hostvol", 403},
		{"GET", "/exec/unknown/json", 403},
		{"POST", "/exec/unknown/start", 403},
	} {
		if status, out := c.do(tc.method, "/v1.45"+tc.uri, "{}"); status != tc.want {
			t.Errorf("%s %s: status %d, want %d (%s)", tc.method, tc.uri, status, tc.want, out)
		}
	}
	// An exec the task created is its own.
	if status, _ := c.do("GET", "/exec/new1/json", ""); status != 200 {
		t.Errorf("exec created through the gate: status %d", status)
	}
	if status, out := c.do("POST", "/containers/mine/exec", `{"Privileged":true}`); status != 403 {
		t.Errorf("privileged exec: %d %s", status, out)
	}
	// Networks: connect only the task's containers (its own one included).
	for body, want := range map[string]int{`{"Container":"mine"}`: 200, `{"Container":"agent"}`: 200, `{"Container":"host"}`: 403, `{}`: 403} {
		if status, out := c.do("POST", "/networks/mynet/connect", body); status != want {
			t.Errorf("connect %s: status %d, want %d (%s)", body, status, want, out)
		}
	}
	if status, _ := c.do("POST", "/networks/hostnet/connect", `{"Container":"mine"}`); status != 403 {
		t.Errorf("connect to another's network: %d", status)
	}
	// The gate hides the task's own container in a network it joined it to.
	if _, out := c.do("GET", "/networks/mynet", ""); strings.Contains(out, `"agent"`) || !strings.Contains(out, `"db"`) {
		t.Errorf("network inspect = %s", out)
	}
	// What the gate forwards names the objects by the full IDs its checks
	// found, never by the task's reference.
	for _, tc := range []struct{ method, uri, want string }{
		{"POST", "/containers/mine/stop", "POST /v1.45/containers/" + mineID + "/stop"},
		{"GET", "/containers/agent/json", "GET /v1.45/containers/" + agentID + "/json"},
		{"GET", "/networks/mynet", "GET /v1.45/networks/" + mynetID},
		{"POST", "/networks/mynet/connect", "POST /v1.45/networks/" + mynetID + "/connect"},
		{"GET", "/volumes/myvol", "GET /v1.45/volumes/myvol"},
		{"DELETE", "/containers/mine", "DELETE /v1.45/containers/" + mineID},
		{"DELETE", "/networks/mynet", "DELETE /v1.45/networks/" + mynetID},
	} {
		body := ""
		if strings.HasSuffix(tc.uri, "/connect") {
			body = `{"Container":"agent","EndpointConfig":{"NetworkID":"hostnet","Aliases":["a"]}}`
		}
		if status, out := c.do(tc.method, "/v1.45"+tc.uri, body); status >= 400 {
			t.Errorf("%s %s: status %d (%s)", tc.method, tc.uri, status, out)
		}
		if got := c.d.saw(tc.want); got == "" {
			t.Errorf("%s %s did not reach the daemon as %s", tc.method, tc.uri, tc.want)
		}
	}
	// The endpoint's NetworkID, which the daemon prefers to the network in
	// the path, is the checked network's; the container goes by its ID.
	if b := c.d.body("POST /v1.45/networks/" + mynetID + "/connect"); !strings.Contains(b, `"NetworkID":"`+mynetID+`"`) ||
		!strings.Contains(b, `"Container":"`+agentID+`"`) {
		t.Errorf("connect body = %s", b)
	}
}

// TestGateForgetsGoneExecs: the daemon forgets an exec some minutes after
// it ended (or with its container), and so does the gate, once it has seen
// enough new ones: a task that runs docker exec in a loop does not grow it
// without bound. The execs the daemon still knows stay the task's.
func TestGateForgetsGoneExecs(t *testing.T) {
	c := newGate(t)
	create := func() string {
		t.Helper()
		status, out := c.do("POST", "/containers/mine/exec", `{"Cmd":["true"]}`)
		var created struct{ Id string }
		if status != http.StatusCreated || json.Unmarshal([]byte(out), &created) != nil {
			t.Fatalf("exec create: %d %s", status, out)
		}
		return created.Id
	}
	gone, kept := create(), create()
	c.d.mu.Lock()
	c.d.execGone[gone] = true
	c.d.mu.Unlock()
	for range execsPruneMin {
		create()
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		if status, _ := c.do("GET", "/exec/"+gone+"/json", ""); status == http.StatusForbidden {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the gate still holds an exec the daemon has forgotten")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if status, out := c.do("GET", "/exec/"+kept+"/json", ""); status != http.StatusOK {
		t.Errorf("an exec the daemon still knows: %d %s", status, out)
	}
}

// TestGateAttachEndsWithTheClient: an attach stream lasts as long as its
// client. One that only stops sending (docker run without -i) still gets
// what the container prints; one that hangs up ends the stream, even of a
// container that prints nothing, instead of holding the gate's handler and
// the daemon's attach until the container writes or exits.
func TestGateAttachEndsWithTheClient(t *testing.T) {
	d, upstream := newDaemon(t)
	g := &Gate{ID: testID, Root: t.TempDir(), Upstream: upstream}
	ended := make(chan struct{}, 2)
	sock := filepath.Join(t.TempDir(), "gate.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.ServeHTTP(w, r)
		ended <- struct{}{}
	})}
	go srv.Serve(l)
	t.Cleanup(func() { srv.Close() })
	attach := func() (client *net.UnixConn, in *bufio.Reader, container net.Conn) {
		t.Helper()
		conn, err := net.Dial("unix", sock)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
		io.WriteString(conn, "POST /v1.45/containers/mine/attach?stream=1&stdout=1 HTTP/1.1\r\nHost: d\r\n"+
			"Connection: Upgrade\r\nUpgrade: tcp\r\n\r\n")
		in = bufio.NewReader(conn)
		resp, err := http.ReadResponse(in, nil)
		if err != nil || resp.StatusCode != http.StatusSwitchingProtocols {
			t.Fatalf("attach: %v %v", resp, err)
		}
		d.mu.Lock()
		defer d.mu.Unlock()
		return conn.(*net.UnixConn), in, d.attached[len(d.attached)-1]
	}

	client, in, container := attach()
	client.CloseWrite()
	time.Sleep(3 * hangupCheck)
	io.WriteString(container, "late\n")
	if line, err := in.ReadString('\n'); line != "late\n" {
		t.Errorf("after the client stopped sending, it got %q, %v; want the container's output", line, err)
	}
	container.Close()
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Fatal("the stream did not end with the container's")
	}

	client, _, _ = attach()
	client.Close()
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Fatal("the stream of a quiet container outlived its client")
	}
}

// TestGateChecksWhatItForwards: a reference that names one of the task's
// objects when the gate checks it, and another (the box, say) when the
// daemon resolves it, cannot reach the other. The task holds back the body
// of an exec create while the gate checks the path, renames its container
// to a prefix of another container's ID, then sends the body; and the same
// with a network it deletes in between.
func TestGateChecksWhatItForwards(t *testing.T) {
	c := newGate(t)
	sock := c.sock
	// Control: by the box's ID prefix, refused.
	if status, _ := c.do("POST", "/v1.45/containers/abcd/exec", `{"Cmd":["id"]}`); status != http.StatusForbidden {
		t.Errorf("exec by the box's ID prefix: %d", status)
	}
	// The task's container is named "abcd", a prefix of the box's ID.
	if status, out := c.do("POST", "/v1.45/containers/mine/rename?name=abcd", ""); status >= 400 {
		t.Fatalf("rename: %d %s", status, out)
	}
	send := func(method, uri, body string, between func()) (int, string) {
		conn, err := net.Dial("unix", sock)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		fmt.Fprintf(conn, "%s %s HTTP/1.1\r\nHost: d\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s",
			method, uri, len(body), body[:1])
		time.Sleep(200 * time.Millisecond) // the gate has the head
		between()
		io.WriteString(conn, body[1:])
		resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		out, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(out)
	}
	status, out := send("POST", "/v1.45/containers/abcd/exec", `{"Cmd":["sh","-c","id"],"User":"0"}`, func() {
		if status, out := c.do("POST", "/v1.45/containers/abcd/rename?name=elsewhere", ""); status >= 400 {
			t.Fatalf("rename: %d %s", status, out)
		}
	})
	c.d.mu.Lock()
	execIn := slices.Clone(c.d.execIn)
	c.d.mu.Unlock()
	if slices.Contains(execIn, hostID) {
		t.Errorf("an exec was created in the box container (answer %d %s)", status, out)
	}
	if status == http.StatusCreated && !slices.Equal(execIn, []string{mineID}) {
		t.Errorf("exec created in %v, want only in the task's own (%s)", execIn, mineID)
	}

	// The network variant: the task's network "abcd" (a prefix of another
	// task's network ID), connected to and deleted in between.
	c.d.mu.Lock()
	c.d.objects = append(c.d.objects, &object{"networks", "9999999999999999999999999999999999999999999999999999999999999999", "abcd",
		map[string]string{LabelTask: testID}})
	c.d.mu.Unlock()
	status, out = send("POST", "/v1.45/networks/abcd/connect", `{"Container":"agent"}`, func() {
		if status, out := c.do("DELETE", "/v1.45/networks/abcd", ""); status >= 400 {
			t.Fatalf("delete: %d %s", status, out)
		}
	})
	if got := c.d.saw("POST /v1.45/networks/" + hostnetID); got != "" {
		t.Errorf("the connect reached another's network: %s", got)
	}
	if got := c.d.saw("POST /v1.45/networks/abcd/"); got != "" {
		t.Errorf("the connect was forwarded by name: %s (answer %d %s)", got, status, out)
	}
}

// TestGateVolumeDeleteWaitsForCreate: a container create that names a volume
// of the task's reaches the daemon while that volume still exists. The task
// deletes the volume through the gate right after the gate checked it for
// the create; were the delete let through first, the daemon would create a
// fresh volume of that name for the container, without the task's label,
// and a close would never remove it. The delete waits for the create
// instead, and still happens.
func TestGateVolumeDeleteWaitsForCreate(t *testing.T) {
	c := newGate(t)
	deleted := make(chan int, 1)
	deleteVolume := func() {
		req, _ := http.NewRequest("DELETE", "http://gate/v1.45/volumes/myvol", nil)
		resp, err := c.http.Do(req)
		if err != nil {
			deleted <- 0
			return
		}
		resp.Body.Close()
		deleted <- resp.StatusCode
	}
	var first atomic.Bool
	c.d.mu.Lock()
	c.d.onInspect = func(kind, ref string) {
		if kind != "volumes" || ref != "myvol" || first.Swap(true) {
			return
		}
		// The create's check: the task deletes the volume now.
		go deleteVolume()
		time.Sleep(500 * time.Millisecond) // time enough for an unhindered delete
	}
	c.d.mu.Unlock()
	status, out := c.do("POST", "/v1.45/containers/create", `{"Image":"x","HostConfig":{"Binds":["myvol:/data"]}}`)
	if status != http.StatusCreated {
		t.Fatalf("create: %d %s", status, out)
	}
	select {
	case s := <-deleted:
		if s != http.StatusNoContent {
			t.Errorf("the delete after the create: status %d", s)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the volume delete never finished")
	}
	c.d.mu.Lock()
	missing := slices.Clone(c.d.volumesMissing)
	c.d.mu.Unlock()
	if len(missing) > 0 {
		t.Errorf("the create reached the daemon after volume %v was deleted: the daemon makes it again, unlabelled", missing)
	}
}

// TestGateReservesTaskContainerNames: a task can neither create a container
// under the name atl gives a task's own container (atl-<slug>-<hash>) nor
// rename one to it, however Docker would read the name: with its leading
// slash, in another case, given twice, or in a form body, which Docker reads
// before the query.
func TestGateReservesTaskContainerNames(t *testing.T) {
	c := newGate(t)
	victim := "atl-victim-1a2b3c"
	for _, name := range []string{victim, "/" + victim, "//" + victim, "ATL-Victim-1A2B3C", "atl-" + testID} {
		q := "?name=" + url.QueryEscape(name)
		if status, out := c.do("POST", "/v1.45/containers/create"+q, `{"Image":"x"}`); status != http.StatusForbidden {
			t.Errorf("create named %q: status %d (%s), want a refusal", name, status, out)
		}
		if status, out := c.do("POST", "/v1.45/containers/mine/rename"+q, ""); status != http.StatusForbidden {
			t.Errorf("rename to %q: status %d (%s), want a refusal", name, status, out)
		}
	}
	twice := "?name=db&name=" + victim
	if status, _ := c.do("POST", "/v1.45/containers/create"+twice, `{"Image":"x"}`); status != http.StatusForbidden {
		t.Errorf("create with the name twice: status %d", status)
	}
	if status, _ := c.do("POST", "/v1.45/containers/mine/rename"+twice, ""); status != http.StatusForbidden {
		t.Errorf("rename with the name twice: status %d", status)
	}
	// Docker reads a form body into the request's values before the query.
	for _, ct := range []string{"application/x-www-form-urlencoded", "Application/X-WWW-Form-Urlencoded; charset=utf-8", "multipart/form-data; boundary=x"} {
		req, _ := http.NewRequest("POST", "http://gate/v1.45/containers/mine/rename?name=fine", strings.NewReader("name="+victim))
		req.Header.Set("Content-Type", ct)
		resp, err := c.http.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("rename with a %s body: status %d, want a refusal", ct, resp.StatusCode)
		}
	}
	for _, r := range c.d.requests {
		if strings.HasPrefix(r, "POST /v1.45/containers/create") || strings.Contains(r, "/rename") {
			t.Errorf("reached the daemon: %s", r)
		}
	}
	// Other names are the task's to use.
	for _, name := range []string{"db", "atl-db", "atlas-1a2b3c", "stack-atl-x-1a2b3c-1"} {
		if status, out := c.do("POST", "/v1.45/containers/create?name="+name, `{"Image":"x"}`); status != http.StatusCreated {
			t.Errorf("create named %q: status %d (%s)", name, status, out)
		}
	}
	if status, out := c.do("POST", "/v1.45/containers/mine/rename?name=db2", ""); status >= 400 {
		t.Errorf("rename to db2: status %d (%s)", status, out)
	}
}

// TestGateNamespace: a new network or volume (created, or named in a mount
// and made by the gate) must have a name in the task's namespace,
// atl_abc123 for testID, compared exactly as dockerd does; an anonymous
// volume needs none, and a volume the task has, of any name, stays its to
// mount. A compose project label on a container, network or volume must be
// in it too (or empty); the key is compose's exactly, as dockerd keeps
// labels. Container names are free but for the pattern of any task's
// namespace, which must be this task's, in any case and with any slash.
func TestGateNamespace(t *testing.T) {
	c := newGate(t)
	ns := ComposeProject(testID)
	if ns != "atl_abc123" {
		t.Fatalf("namespace %q", ns)
	}
	c.d.mu.Lock()
	c.d.objects = append(c.d.objects,
		&object{"volumes", "shop_data", "shop_data", map[string]string{LabelTask: testID}},                 // made before the namespace
		&object{"volumes", "atl_def456_data", "atl_def456_data", map[string]string{LabelTask: "t-def456"}}) // another task's
	c.d.mu.Unlock()
	reached := func(prefix string) int {
		c.d.mu.Lock()
		defer c.d.mu.Unlock()
		n := 0
		for _, r := range c.d.requests {
			if strings.HasPrefix(r, prefix) {
				n++
			}
		}
		return n
	}
	in := []string{ns, ns + "_default", ns + "-api_default", ns + "_db-data"}
	out := []string{"default", "shop_default", "data", "ATL_ABC123_default", "Atl_abc123", "atl_abc1234_x", "atl_abc123x",
		"atl_def456_default", "atl-abc123_x", "/" + ns + "_x", " " + ns, "x" + ns}
	for _, kind := range []string{"networks", "volumes"} {
		for _, name := range in {
			if status, body := c.do("POST", "/v1.45/"+kind+"/create", `{"Name":"`+name+`"}`); status != http.StatusCreated {
				t.Errorf("%s create %q: status %d (%s)", kind, name, status, body)
			}
		}
		before := reached("POST /v1.45/" + kind + "/create")
		for _, name := range out {
			status, body := c.do("POST", "/v1.45/"+kind+"/create", `{"Name":"`+name+`"}`)
			if status != http.StatusForbidden || !strings.Contains(body, "start with atl_abc123_ or atl_abc123-") {
				t.Errorf("%s create %q: status %d (%s), want a refusal that names the namespace", kind, name, status, body)
			}
		}
		for _, body := range []string{`{}`, `{"Name":5}`, `{"name":"shop_data"}`, `{"Name":"` + ns + `","nAme":"shop_data"}`} {
			status, _ := c.do("POST", "/v1.45/"+kind+"/create", body)
			if anonymous := kind == "volumes" && body == `{}`; anonymous != (status == http.StatusCreated) {
				t.Errorf("%s create %s: status %d", kind, body, status)
			}
		}
		if n := reached("POST /v1.45/" + kind + "/create"); n != before+map[string]int{"networks": 0, "volumes": 1}[kind] {
			t.Errorf("%d refused %s creates reached the daemon", n-before, kind)
		}
	}
	if status, body := c.do("POST", "/networks/create", `{"Name":"default"}`); !strings.Contains(body, "name it atl_abc123_default, or use -p atl_abc123-") {
		t.Errorf("refusal %d %s does not say what to do", status, body)
	}
	// A network may also be named a canonical lower-case UUID, as
	// testcontainers names its networks; nothing else outside the
	// namespace, and no volume. Its compose project label is checked all
	// the same.
	uuid := "0b1f6a2e-3c4d-4e5f-8a9b-0c1d2e3f4a5b"
	if status, body := c.do("POST", "/networks/create", `{"Name":"`+uuid+`","Labels":{"org.testcontainers":"true"}}`); status != http.StatusCreated {
		t.Errorf("network named %s: status %d (%s)", uuid, status, body)
	}
	if b := c.d.body("POST /networks/create"); !strings.Contains(b, `"Name":"`+uuid+`"`) || !strings.Contains(b, `"`+LabelTask+`":"`+testID+`"`) {
		t.Errorf("network create reached the daemon as %s", b)
	}
	before := reached("POST /networks/create")
	for _, name := range []string{strings.ToUpper(uuid), "{" + uuid + "}", uuid + "-x", uuid + "_default", "x" + uuid, " " + uuid,
		"0b1f6a2e3c4d4e5f8a9b0c1d2e3f4a5b", "0b1f6a2e-3c4d-4e5f-8a9b-0c1d2e3f4a5", "0b1f6a2e-3c4d-4e5f-8a9b-0c1d2e3f4a5g"} {
		if status, body := c.do("POST", "/networks/create", `{"Name":"`+name+`"}`); status != http.StatusForbidden {
			t.Errorf("network named %q: status %d (%s), want a refusal", name, status, body)
		}
	}
	if status, body := c.do("POST", "/networks/create", `{"Name":"`+uuid+`","Labels":{"com.docker.compose.project":"shop"}}`); status != http.StatusForbidden {
		t.Errorf("UUID network with a host project label: status %d (%s), want a refusal", status, body)
	}
	if reached("POST /networks/create") != before {
		t.Error("a refused network create reached the daemon")
	}
	if status, body := c.do("POST", "/volumes/create", `{"Name":"`+uuid+`"}`); status != http.StatusForbidden {
		t.Errorf("volume named %s: status %d (%s), want a refusal", uuid, status, body)
	}

	// Volumes named in mounts: a new one only in the namespace; one the
	// task has, by any name.
	for _, hc := range []string{
		`{"Binds":["` + ns + `_cache:/c"]}`,
		`{"Mounts":[{"Type":"volume","Source":"` + ns + `_m","Target":"/m"}]}`,
		`{"Binds":["shop_data:/d","myvol:/e"]}`,
		`{"Mounts":[{"Type":"volume","Source":"shop_data","Target":"/d"},{"Type":"volume","Target":"/anon"}]}`,
	} {
		if status, body := c.do("POST", "/containers/create", `{"Image":"x","HostConfig":`+hc+`}`); status != http.StatusCreated {
			t.Errorf("create with %s: status %d (%s)", hc, status, body)
		}
	}
	if status, body := c.do("GET", "/volumes/shop_data", ""); status != http.StatusOK {
		t.Errorf("inspect the task's volume of an old name: %d %s", status, body)
	}
	before, made := reached("POST /containers/create"), reached("POST /volumes/create")
	for _, hc := range []string{
		`{"Binds":["data:/d"]}`,
		`{"Binds":["ATL_ABC123_data:/d"]}`,
		`{"Binds":["atl_def456_x:/d"]}`,
		`{"Binds":["atl_def456_data:/d"]}`, // there, another task's
		`{"Mounts":[{"Type":"volume","Source":"data","Target":"/d"}]}`,
		`{"Binds":["` + ns + `_ok:/a","data:/d"]}`,
	} {
		if status, body := c.do("POST", "/containers/create", `{"Image":"x","HostConfig":`+hc+`}`); status != http.StatusForbidden {
			t.Errorf("create with %s: status %d (%s), want a refusal", hc, status, body)
		}
	}
	if reached("POST /containers/create") != before {
		t.Error("a refused container create reached the daemon")
	}
	if n := reached("POST /volumes/create") - made; n != 1 { // atl_abc123_ok only
		t.Errorf("%d volumes made for refused creates, want 1", n)
	}

	// The compose project label.
	label := func(v string) string { return `{"Labels":{"com.docker.compose.project":` + v + `}}` }
	for _, uri := range []string{"/containers/create", "/volumes/create", "/networks/create"} {
		named := func(body string) string {
			if uri == "/networks/create" {
				return strings.Replace(body, "{", `{"Name":"`+ns+`_n",`, 1)
			}
			return body
		}
		for _, v := range []string{`"` + ns + `"`, `"` + ns + `-api"`, `"` + ns + `_x"`, `""`} {
			if status, body := c.do("POST", uri, named(label(v))); status != http.StatusCreated {
				t.Errorf("%s with project %s: status %d (%s)", uri, v, status, body)
			}
		}
		for _, body := range []string{
			label(`"shop"`), label(`"atl_def456"`), label(`"ATL_ABC123"`), label(`"atl_abc1234"`), label(`5`), label(`null`),
			// A key given twice: the gate forwards the one it checked,
			// as dockerd would read it (the last).
			`{"Labels":{"com.docker.compose.project":"` + ns + `","com.docker.compose.project":"shop"}}`,
			// Labels in another spelling of the field.
			`{"labels":{"com.docker.compose.project":"shop"}}`,
			`{"Labels":{},"LABELS":{"com.docker.compose.project":"shop"}}`,
		} {
			if status, out := c.do("POST", uri, named(body)); status != http.StatusForbidden || !strings.Contains(out, "atelier gate:") {
				t.Errorf("%s %s: status %d (%s), want a refusal", uri, body, status, out)
			}
		}
		body := `{"Labels":{"com.docker.compose.project":"shop","com.docker.compose.project":"` + ns + `"}}`
		if status, out := c.do("POST", uri, named(body)); status != http.StatusCreated {
			t.Errorf("%s %s: status %d (%s)", uri, body, status, out)
		}
		if b := c.d.body("POST " + uri); strings.Contains(b, "shop") || !strings.Contains(b, `"com.docker.compose.project":"`+ns+`"`) {
			t.Errorf("%s reached the daemon as %s", uri, b)
		}
		// Other spellings of the key are other labels: compose reads none.
		body = `{"Labels":{"COM.DOCKER.COMPOSE.PROJECT":"shop","com.docker.compose.project.working_dir":"/x"}}`
		if status, out := c.do("POST", uri, named(body)); status != http.StatusCreated {
			t.Errorf("%s %s: status %d (%s)", uri, body, status, out)
		}
	}
	// A container takes the labels of its image that its own do not set:
	// the gate sets compose's, empty (no project), unless the task did.
	if b := c.d.body("POST /containers/create"); !strings.Contains(b, `"com.docker.compose.project":""`) || !strings.Contains(b, `"COM.DOCKER.COMPOSE.PROJECT":"shop"`) {
		t.Errorf("create reached the daemon as %s", b)
	}
	if status, _ := c.do("POST", "/containers/create", label(`"`+ns+`-api"`)); status != http.StatusCreated ||
		!strings.Contains(c.d.body("POST /containers/create"), `"com.docker.compose.project":"`+ns+`-api"`) {
		t.Errorf("the task's own project label was not kept: %s", c.d.body("POST /containers/create"))
	}
	if b := c.d.body("POST /volumes/create"); strings.Contains(b, `"com.docker.compose.project":""`) {
		t.Errorf("a volume got an empty project label: %s", b)
	}

	// Container names: free, but for the pattern of a namespace, which
	// must be this task's.
	for _, name := range []string{"atl_def456-db-1", "/atl_def456-db-1", "//atl_def456-db-1", "ATL_DEF456-db-1", "atl_def456",
		"atl_def456_x", "Atl_Abc123-db-1", "ATL_ABC123", "//" + ns + "-db-1"} {
		q := "?name=" + url.QueryEscape(name)
		if status, out := c.do("POST", "/v1.45/containers/create"+q, `{"Image":"x"}`); status != http.StatusForbidden {
			t.Errorf("create named %q: status %d (%s), want a refusal", name, status, out)
		}
		if status, out := c.do("POST", "/v1.45/containers/mine/rename"+q, ""); status != http.StatusForbidden {
			t.Errorf("rename to %q: status %d (%s), want a refusal", name, status, out)
		}
	}
	if status, out := c.do("POST", "/v1.45/containers/mine/rename?name=db&name=atl_def456-db-1", ""); status != http.StatusForbidden {
		t.Errorf("rename with a second name: status %d (%s)", status, out)
	}
	if reached("POST /v1.45/containers/create") != 0 || reached("POST /v1.45/containers/"+mineID+"/rename") != 0 {
		t.Error("a refused create or rename reached the daemon")
	}
	for _, name := range []string{ns + "-db-1", "/" + ns + "-db-1", ns, ns + "_x", "db", "shop-db-1", "testcontainers-ryuk-0b1f",
		"atl_abc1234-x", "atl_xyz123-db", "my-atl_def456-x"} {
		q := "?name=" + url.QueryEscape(name)
		if status, out := c.do("POST", "/v1.45/containers/create"+q, `{"Image":"x"}`); status != http.StatusCreated {
			t.Errorf("create named %q: status %d (%s)", name, status, out)
		}
		if status, out := c.do("POST", "/v1.45/containers/"+mineID+"/rename"+q, ""); status >= 400 {
			t.Errorf("rename to %q: status %d (%s)", name, status, out)
		}
	}
}

// TestGateOwnContainerByLabelsOnly: a container is the task's own one only
// if it has atelier.agent=<id> and no atelier.task label. A task cannot set
// atelier.agent on a container through its gate, but a container takes the
// labels of its image, which the task can build.
func TestGateOwnContainerByLabelsOnly(t *testing.T) {
	c := newGate(t)
	c.d.mu.Lock()
	c.d.objects = append(c.d.objects, &object{"containers", "5555555555555555555555555555555555555555555555555555555555555555", "fake-own",
		map[string]string{LabelAgent: testID, LabelTask: "someone-else"}})
	c.d.mu.Unlock()
	for _, tc := range []struct{ method, uri string }{
		{"GET", "/containers/fake-own/json"},
		{"POST", "/containers/fake-own/exec"},
	} {
		if status, out := c.do(tc.method, "/v1.45"+tc.uri, "{}"); status != http.StatusForbidden {
			t.Errorf("%s %s: status %d (%s), want 403", tc.method, tc.uri, status, out)
		}
	}
}

// TestGateEndSession: when a session ends, the gate starts the end script
// for it, detached, in the task's own container by the ID its labels were
// checked on; the exec is not one the task may then use.
func TestGateEndSession(t *testing.T) {
	c := newGate(t)
	if err := c.g.EndSession(42); err != nil {
		t.Fatal(err)
	}
	var create struct{ Cmd []string }
	if err := json.Unmarshal([]byte(c.d.body("POST /containers/"+agentID+"/exec")), &create); err != nil ||
		!slices.Equal(create.Cmd, EndSessionCmd(42)) {
		t.Errorf("exec create in the own container: %q, %v", create.Cmd, err)
	}
	if b := c.d.body("POST /exec/new1/start"); !strings.Contains(b, `"Detach":true`) {
		t.Errorf("exec start body = %q", b)
	}
	if status, _ := c.do("GET", "/exec/new1/json", ""); status != http.StatusForbidden {
		t.Errorf("the task may use the gate's exec: %d", status)
	}
	// No own container: nothing started.
	c.g.Agent = "missing"
	if err := c.g.EndSession(43); err == nil {
		t.Error("EndSession without the own container did not fail")
	}
}

func TestGateListsOnlyTheTask(t *testing.T) {
	c := newGate(t)
	own := LabelTask + "=" + testID
	for uri, want := range map[string]string{
		"/containers/json?all=1": `{"label":{"` + own + `":true}}`,
		"/networks?filters=" + url.QueryEscape(`{"name":{"x_default":true}}`):            `"label":{"` + own + `":true}`,
		"/volumes?filters=" + url.QueryEscape(`{"label":{"com.docker.compose=x":true}}`): `"` + own + `":true`,
		"/events?filters=" + url.QueryEscape(`{"type":["container"]}`):                   `"label":["` + own + `"]`,
		"/containers/json?filters=" + url.QueryEscape(`{"label":["a=b"]}`):               `"label":["a=b","` + own + `"]`,
	} {
		if status, out := c.do("GET", uri, ""); status != 200 {
			t.Fatalf("%s: %d %s", uri, status, out)
		}
		path, _, _ := strings.Cut(uri, "?")
		if got := c.d.saw("GET " + path); !strings.Contains(got, want) {
			t.Errorf("%s reached the daemon as %s, want filters with %s", uri, got, want)
		}
	}
}

// TestGateNullJSON: JSON null where the gate expects an object (filters,
// build labels, a request body) is read as an empty one, as dockerd reads
// it, and still gets the task's label.
func TestGateNullJSON(t *testing.T) {
	c := newGate(t)
	own := LabelTask + "=" + testID
	for _, tc := range []struct{ method, uri, body, saw, want string }{
		{"GET", "/containers/json?filters=null", "", "GET /containers/json", `"label":{"` + own + `":true}`},
		{"POST", "/build?labels=null", "", "POST /build", `"` + LabelTask + `":"` + testID + `"`},
	} {
		if status, out := c.do(tc.method, tc.uri, tc.body); status >= 400 {
			t.Errorf("%s %s: status %d (%s), want it forwarded", tc.method, tc.uri, status, out)
		}
		if got := c.d.saw(tc.saw); !strings.Contains(got, tc.want) {
			t.Errorf("%s %s reached the daemon as %q, want %s", tc.method, tc.uri, got, tc.want)
		}
	}
	for _, uri := range []string{"/containers/create", "/volumes/create"} {
		if status, out := c.do("POST", uri, "null"); status != http.StatusCreated {
			t.Errorf("POST %s null: status %d (%s), want it forwarded", uri, status, out)
		}
		if b := c.d.body("POST " + uri); !strings.Contains(b, `"`+LabelTask+`":"`+testID+`"`) {
			t.Errorf("POST %s null reached the daemon as %s, want the task's label", uri, b)
		}
	}
	// A network needs a name, in the task's namespace.
	if status, out := c.do("POST", "/networks/create", "null"); status != http.StatusForbidden || !strings.Contains(out, "atl_abc123") {
		t.Errorf("POST /networks/create null: status %d (%s), want a refusal that names the namespace", status, out)
	}
}

// TestGateRequestBodyLimit: the gate reads a JSON request body into the
// host's memory, so it refuses one over maxRequestBody before the daemon
// sees it; one under it goes through.
func TestGateRequestBodyLimit(t *testing.T) {
	c := newGate(t)
	for _, uri := range []string{"/containers/create", "/volumes/create"} {
		big := `{"Labels":{"x":"` + strings.Repeat("x", maxRequestBody) + `"}}`
		before := len(c.d.requests)
		if status, out := c.do("POST", uri, big); status != http.StatusBadRequest || !strings.Contains(out, "over 4 MiB") {
			t.Errorf("POST %s of %d bytes: status %d (%.200s), want it refused", uri, len(big), status, out)
		}
		for _, r := range c.d.requests[before:] {
			if strings.HasPrefix(r, "POST "+uri) {
				t.Errorf("POST %s: the request reached the daemon", uri)
			}
		}
		fits := `{"Labels":{"x":"` + strings.Repeat("x", maxRequestBody-100) + `"}}`
		if status, out := c.do("POST", uri, fits); status != http.StatusCreated {
			t.Errorf("POST %s of %d bytes: status %d (%.200s), want it forwarded", uri, len(fits), status, out)
		}
	}
}

func TestGateRefusesEverythingElse(t *testing.T) {
	c := newGate(t)
	for _, tc := range []struct{ method, uri, body string }{
		{"POST", "/containers/prune", ""},
		{"POST", "/volumes/prune", ""},
		{"DELETE", "/images/postgres", ""},
		{"POST", "/images/load", ""},
		{"POST", "/images/create?fromSrc=-", ""},
		{"POST", "/commit?container=mine", ""},
		{"GET", "/system/df", ""},
		{"POST", "/swarm/init", ""},
		{"POST", "/session", ""},
		{"POST", "/build?version=2", ""},
		{"POST", "/build?networkmode=host", ""},
		{"POST", "/build?cgroupparent=" + url.QueryEscape("/system.slice"), ""},
		{"POST", "/build?securityopt=" + url.QueryEscape("seccomp=unconfined"), ""},
		{"POST", "/build?securityopt=", ""},
		{"POST", "/build?remote=" + url.QueryEscape("git@github.com:org/private.git"), ""},
		{"POST", "/build?remote=" + url.QueryEscape("https://example.com/context.tar"), ""},
		{"POST", "/containers/mine/update", "{}"},
		{"GET", "/containers/mine/export", ""},
		{"GET", "/containers/mine%2Fx/json", ""},
		{"POST", "/volumes/create", `{"Name":"atl_abc123_evil","DriverOpts":{"type":"none","o":"bind","device":"/"}}`},
		{"POST", "/volumes/create", `{"Name":"atl_abc123_evil","Driver":"nfs"}`},
		{"POST", "/networks/create", `{"Name":"atl_abc123_n","Driver":"host"}`},
		{"POST", "/networks/create", `{"Name":"atl_abc123_n","Options":{"com.docker.network.bridge.name":"docker0"}}`},
		{"POST", "/networks/create", `{"Name":"atl_abc123_n","ConfigFrom":{"Network":"hostnet"}}`},
		{"POST", "/networks/create", `{"Name":"atl_abc123_n","Options":{"com.docker.network.bridge.name":""}}`},
		{"POST", "/volumes/create", `{"Name":"atl_abc123_evil","DriverOpts":{"type":""}}`},
		{"POST", "/volumes/create", `{"Name":"atl_abc123_evil","Driver":["nfs"]}`},
		{"POST", "/networks/create", `{"Name":"atl_abc123_n","Driver":["host"]}`},
		{"POST", "/networks/create", `{"Name":"atl_abc123_n","Scope":["swarm"]}`},
		// API versions before 1.24 (Docker 24 and older) apply a
		// HostConfig sent with a start.
		{"POST", "/v1.23/containers/mine/start", `{"Privileged":true,"Binds":["/:/host"]}`},
		// Docker 17.09 and older (experimental) restore a checkpoint from
		// any host directory.
		{"POST", "/containers/mine/start?checkpoint=c1&checkpoint-dir=" + url.QueryEscape(c.root+"/cp"), ""},
	} {
		before := len(c.d.requests)
		if status, out := c.do(tc.method, tc.uri, tc.body); status != http.StatusForbidden {
			t.Errorf("%s %s %s: status %d (%s), want 403", tc.method, tc.uri, tc.body, status, out)
		}
		for _, r := range c.d.requests[before:] {
			if !strings.HasPrefix(r, "GET ") {
				t.Errorf("%s %s: %s reached the daemon", tc.method, tc.uri, r)
			}
		}
	}
	// What a task needs still passes.
	for _, tc := range []struct{ method, uri, body string }{
		{"GET", "/_ping", ""},
		{"GET", "/v1.45/version", ""},
		{"GET", "/images/localstack/localstack:4/json", ""},
		{"POST", "/images/create?fromImage=postgres&tag=17", ""},
		{"POST", "/build?networkmode=default", ""},
		{"POST", "/volumes/create", `{"Name":"atl_abc123_data"}`},
		{"POST", "/volumes/create", `{"Name":"atl_abc123_data","DriverOpts":{}}`},
		{"POST", "/networks/create", `{"Name":"atl_abc123_n","Options":{},"ConfigFrom":null,"Driver":null,"Scope":null}`},
		{"POST", "/volumes/create", `{"Name":"atl_abc123_data","Driver":null}`},
		{"POST", "/containers/create", `{"Image":"x","HostConfig":null,"NetworkingConfig":null}`},
		{"POST", "/containers/create", `{"Image":"x","HostConfig":{"Binds":null,"Mounts":[{"Type":"tmpfs","Target":"/t","Source":null,"BindOptions":null,"VolumeOptions":null}],` +
			`"VolumesFrom":null,"LogConfig":{"Type":null,"Config":null},"IpcMode":null,"CgroupnsMode":null,"NetworkMode":null}}`},
		{"POST", "/containers/mine/start", ""},
		{"POST", "/containers/mine/start", "{}"},
		{"POST", "/containers/create", `{"Hostname":"h","Domainname":"d","User":"1000","AttachStdin":false,"AttachStdout":true,` +
			`"AttachStderr":true,"ExposedPorts":{"5432/tcp":{}},"Tty":true,"OpenStdin":true,"StdinOnce":false,"Env":["A=1"],` +
			`"Cmd":["x"],"Healthcheck":{"Test":["NONE"]},"ArgsEscaped":false,"Image":"postgres","Volumes":{"/d":{}},` +
			`"WorkingDir":"/","Entrypoint":["sh"],"NetworkDisabled":false,"MacAddress":"","OnBuild":null,"Labels":{},` +
			`"StopSignal":"SIGINT","StopTimeout":5,"Shell":["sh"],"HostConfig":{"Sysctls":{},"Annotations":null},"NetworkingConfig":{}}`},
		{"POST", "/networks/create", `{"Name":"atl_abc123_n","Driver":"bridge","IPAM":{"Config":[{"Subnet":"10.1.0.0/24"}]}}`},
	} {
		if status, out := c.do(tc.method, tc.uri, tc.body); status >= 400 {
			t.Errorf("%s %s: status %d (%s), want it forwarded", tc.method, tc.uri, status, out)
		}
	}
	// A network the task creates is labelled, and its own container joins it.
	if b := c.d.body("POST /networks/create"); !strings.Contains(b, `"atelier.task":"`+testID+`"`) {
		t.Errorf("network create body = %s", b)
	}
	if b := c.d.body("POST /networks/new1/connect"); !strings.Contains(b, `"`+agentID+`"`) {
		t.Errorf("the task's own container was not joined to its new network: %q", b)
	}
}

// TestGateKeysInAnyCase: dockerd decodes a request body with encoding/json,
// which takes a key for a field in any case, Unicode folding included
// ("hoſtconfig" is HostConfig), and lets a later spelling add to or
// override what an earlier one set. A key the gate reads, in another
// spelling, would reach the daemon unchecked: it is refused. Keys of
// maps (labels, tmpfs paths) are not field names and stay as they are.
func TestGateKeysInAnyCase(t *testing.T) {
	c := newGate(t)
	for _, tc := range []struct{ uri, body string }{
		{"/containers/create", `{"Image":"x","hostconfig":{"Privileged":true}}`},
		{"/containers/create", `{"Image":"x","HostConfig":{},"hoſtconfig":{"Binds":["/:/host"]}}`},
		{"/containers/create", `{"HostConfig":{"maskedpaths":[]}}`},
		{"/containers/create", `{"HostConfig":{"LogConfig":{"type":"syslog"}}}`},
		{"/containers/create", `{"HostConfig":{"Mounts":[{"Type":"volume","type":"bind","source":"/","Target":"/h"}]}}`},
		{"/containers/create", `{"HostConfig":{"Mounts":[{"Type":"bind","Source":"` + c.root + `","Target":"/h","BindOptions":{"propagation":"shared"}}]}}`},
		{"/containers/create", `{"HostConfig":{"Mounts":[{"Type":"volume","Source":"myvol","Target":"/h","VolumeOptions":{"driverconfig":{"Name":"x"}}}]}}`},
		{"/containers/create", `{"Labels":{},"labels":null}`},
		{"/containers/create", `{"networkingconfig":{"EndpointsConfig":{"hostnet":{}}}}`},
		{"/containers/create", `{"NetworkingConfig":{"endpointsconfig":{"hostnet":{}}}}`},
		{"/containers/create", `{"NetworkingConfig":{"EndpointsConfig":{"mynet":{"networkid":"` + hostnetID + `"}}}}`},
		{"/containers/mine/exec", `{"Cmd":["id"],"privileged":true}`},
		{"/volumes/create", `{"Name":"atl_abc123_evil","driveropts":{"type":"none","o":"bind","device":"/"}}`},
		{"/networks/create", `{"Name":"atl_abc123_n","labels":null}`},
		{"/networks/mynet/connect", `{"Container":"mine","container":"other"}`},
		{"/networks/mynet/connect", `{"Container":"mine","endpointconfig":{"NetworkID":"` + hostnetID + `"}}`},
		{"/networks/mynet/connect", `{"Container":"mine","EndpointConfig":{"networkid":"` + hostnetID + `"}}`},
	} {
		c.d.mu.Lock()
		before := len(c.d.requests)
		c.d.mu.Unlock()
		if status, out := c.do("POST", tc.uri, tc.body); status != http.StatusForbidden || !strings.Contains(out, "atelier gate:") {
			t.Errorf("POST %s %s: status %d (%s), want a refusal", tc.uri, tc.body, status, out)
		}
		c.d.mu.Lock()
		for _, r := range c.d.requests[before:] {
			if !strings.HasPrefix(r, "GET ") {
				t.Errorf("POST %s %s: %s reached the daemon", tc.uri, tc.body, r)
			}
		}
		c.d.mu.Unlock()
	}
	body := `{"Labels":{"labels":"1","Type":"x"},"HostConfig":{"Tmpfs":{"/hostconfig":""}},"Volumes":{"/source":{}}}`
	if status, out := c.do("POST", "/containers/create", body); status != http.StatusCreated {
		t.Errorf("create with such map keys: status %d (%s), want it forwarded", status, out)
	}
}

// TestGateImageNames: a build or a pull may not create or move a tag that
// atl runs its own containers from (the default task image, every
// workspace's own atelier-task-<workspace>, the box image, the workspace's
// and the projects' images, in any spelling dockerd reads as the same); a
// build may only name tags in the task's namespace (see
// TestGateBuildTagNamespace), while a pull may re-pull any (it brings only
// what the registry has under that name); a pull by digest moves no tag; a
// build may not pull (--pull,
// --platform: the builder would store FROM images under their names); and
// every image a task builds carries its label. The other endpoints that
// name images (tag, import, load, commit) stay refused.
func TestGateImageNames(t *testing.T) { eachLedger(t, gateImageNames) }

func gateImageNames(t *testing.T, ledger func(*Gate)) {
	reserved := []string{"ghcr.io/you/alpha-dev:2", ""}
	c := newGateWith(t, func(g *Gate) { ledger(g); g.Reserved = func() ([]string, error) { return reserved, nil } })
	for _, uri := range []string{
		"/build?t=atelier-task",
		"/build?t=ok-name&t=atelier-task:latest",
		"/build?t=docker.io/library/atelier-task",
		"/build?t=index.docker.io/library/atelier-task:latest",
		"/build?t=library/atelier-task",
		"/build?t=atelier",
		"/build?t=GHCR.IO/you/alpha-dev:2",
		"/build?t=localstack/localstack:4", // pulled by someone, outside the namespace
		"/build?t=Bad/Name",
		"/build?pull=1",
		"/build?t=new-tool&pull=true",
		"/build?pull=0&pull=1",
		"/build?platform=linux/arm64",
		"/v1.45/build?t=atelier-task",
		"/images/create?fromImage=atelier-task",
		"/images/create?fromImage=atelier-task&tag=latest",
		"/images/create?fromImage=docker.io/library/atelier-task:latest",
		"/images/create?fromImage=atelier-task-alpha", // a workspace's own, any workspace
		"/images/create?fromImage=docker.io/library/atelier-task-beta&tag=latest",
		"/build?t=atelier-task-alpha:2",
		"/images/create?fromImage=ghcr.io/you/alpha-dev&tag=2",
		"/images/create?fromImage=postgres", // every tag
		"/images/create?fromImage=postgres&fromImage=atelier-task&tag=latest",
		"/images/create?fromImage=atelier-task@sha256:" + strings.Repeat("a", 64) + "&tag=latest",
		"/images/create?fromImage=x&fromSrc=-&repo=atelier-task",
		"/images/atelier-task/tag?repo=x",
		"/images/x/tag?repo=atelier-task&tag=latest",
		"/images/load",
		"/commit?container=mine&repo=atelier-task",
	} {
		before := len(c.d.requests)
		if status, out := c.do("POST", uri, ""); status != http.StatusForbidden && status != http.StatusBadRequest {
			t.Errorf("POST %s: status %d (%s), want refused", uri, status, out)
		}
		for _, r := range c.d.requests[before:] {
			if !strings.HasPrefix(r, "GET ") {
				t.Errorf("POST %s: %s reached the daemon", uri, r)
			}
		}
	}
	for _, uri := range []string{
		"/build?t=atl_abc123-new-tool",
		"/build?t=atl_abc123-my-tool:dev&t=atl_abc123/new-tool:2",
		"/build?t=atl_abc123",
		"/build?t=atl_abc123_tool&pull=0&platform=",
		"/build",
		"/images/create?fromImage=postgres&tag=17",
		"/images/create?fromImage=atelier-task@sha256:" + strings.Repeat("a", 64),
		"/images/create?fromImage=atelier-task&tag=sha256:" + strings.Repeat("a", 64),
		"/images/create?fromImage=ghcr.io/you/alpha-dev&tag=3",
		// A re-pull of an image someone else pulled: only the registry's content.
		"/images/create?fromImage=localstack/localstack&tag=4",
		"/images/create?fromImage=other-tool:latest",
		"/images/create?fromImage=atelier-tasks&tag=1",
		"/images/create?fromImage=atelier-task-alpha@sha256:" + strings.Repeat("a", 64),
		"/images/create?fromImage=index.docker.io/library/other-tool&tag=latest",
	} {
		if status, out := c.do("POST", uri, ""); status >= 400 {
			t.Errorf("POST %s: status %d (%s), want it forwarded", uri, status, out)
		}
	}
	if _, out := c.do("POST", "/build?t=localstack/localstack:4", ""); !strings.Contains(out, "-t atl_abc123-") {
		t.Errorf("refusal of a tag outside the namespace: %s", out)
	}
	if got := c.d.saw("POST /build?"); !strings.Contains(got, `"atelier.task":"`+testID+`"`) {
		t.Errorf("build not labelled: %s", got)
	}
	if status, _ := c.do("POST", "/build?t=atl_abc123-x&labels="+url.QueryEscape(`{"atelier.agent":"`+testID+`","a":"b"}`), ""); status >= 400 {
		t.Errorf("build with labels: %d", status)
	} else if got := c.d.saw("POST /build?"); strings.Contains(got, "atelier.agent") || !strings.Contains(got, `"a":"b"`) {
		t.Errorf("build labels: %s", got)
	}
	// What atl uses cannot be read: refused.
	c.g.Reserved = func() ([]string, error) { return nil, errors.New("projects unreadable") }
	if status, out := c.do("POST", "/build?t=atl_abc123-new-tool", ""); status != http.StatusForbidden {
		t.Errorf("unreadable reserved names: %d %s", status, out)
	}
}

// lockedLog is a gate log tests can read while the gate writes it.
type lockedLog struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *lockedLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// TestGateReadOnlyMounts: a listed host file, or a path inside a listed
// directory, may be bind-mounted (Binds, both forms, and Mounts), read-only
// only: a read-write request is made read-only in what reaches the daemon,
// and the gate log says so; a task-dir symlink to a listed path is mounted
// as that path, read-only. Unlisted outside paths, a task-dir symlink to
// one, a listed directory's parent, a missing path inside a listed
// directory (the daemon would create it) and a symlink to nothing in one
// (a daemon in a VM would resolve it there) are still refused.
func TestGateReadOnlyMounts(t *testing.T) {
	host, err := filepath.EvalSymlinks(t.TempDir()) // stands for the host's home, say
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(host, "npmrc")
	certs := filepath.Join(host, "certs")
	for _, f := range []string{file, filepath.Join(certs, "ca.pem"), filepath.Join(host, "secret")} {
		if err := os.MkdirAll(filepath.Dir(f), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f, []byte("x\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("/nonexistent-atl-test/root", filepath.Join(certs, "gone")); err != nil {
		t.Fatal(err)
	}
	logs := &lockedLog{}
	c := newGateWith(t, func(g *Gate) {
		g.ROMounts = []string{file, certs}
		g.Log = log.New(logs, "", 0)
	})
	for _, l := range []struct{ name, target string }{{"tolisted", file}, {"tosecret", filepath.Join(host, "secret")}, {"tohost", host}} {
		if err := os.Symlink(l.target, filepath.Join(c.root, l.name)); err != nil {
			t.Fatal(err)
		}
	}
	// create sends body and returns the HostConfig the daemon got.
	create := func(body string) (int, string, map[string]any) {
		t.Helper()
		c.d.mu.Lock()
		delete(c.d.bodies, "POST /v1.45/containers/create")
		c.d.mu.Unlock()
		status, out := c.do("POST", "/v1.45/containers/create", body)
		var sent struct{ HostConfig map[string]any }
		if b := c.d.body("POST /v1.45/containers/create"); b != "" {
			if err := json.Unmarshal([]byte(b), &sent); err != nil {
				t.Fatal(err)
			}
		}
		return status, out, sent.HostConfig
	}
	binds := func(hc map[string]any) string {
		list, _ := hc["Binds"].([]any)
		var out []string
		for _, b := range list {
			out = append(out, b.(string))
		}
		return strings.Join(out, " ")
	}
	for _, tc := range []struct{ in, want string }{
		{file + ":/x", file + ":/x:ro"},
		{file + ":/x:rw", file + ":/x:ro"},
		{file + ":/x:ro", file + ":/x:ro"},
		{file + ":/x:rw,z", file + ":/x:ro"},
		{file + ":/x:Z,ro", file + ":/x:ro"},
		{file + ":/x:cached", file + ":/x:cached,ro"},
		{certs + "/ca.pem:/etc/ssl/ca.pem", certs + "/ca.pem:/etc/ssl/ca.pem:ro"},
		{certs + ":/certs:rw", certs + ":/certs:ro"},
		{c.root + "/tolisted:/x", file + ":/x:ro"},
		{c.root + "/x:/x:rw,z", c.root + "/x:/x:rw,z"}, // the task dir: as before
	} {
		status, out, hc := create(`{"HostConfig":{"Binds":["` + tc.in + `"]}}`)
		if status != http.StatusCreated || binds(hc) != tc.want {
			t.Errorf("bind %s: status %d %s, daemon got %q, want %q", tc.in, status, out, binds(hc), tc.want)
		}
	}
	if l := logs.String(); !strings.Contains(l, "note  bind of "+file+" made read-only: a path of $ATL_SANDBOX_MOUNTS") ||
		!strings.Contains(l, "option z dropped") {
		t.Errorf("gate log:\n%s", l)
	}

	for _, ro := range []string{``, `"ReadOnly":false,`, `"ReadOnly":true,`} {
		status, out, hc := create(`{"HostConfig":{"Mounts":[{"Type":"bind","Source":"` + c.root + `/tolisted","Target":"/x",` + ro +
			`"BindOptions":{"ReadOnlyNonRecursive":true}}]}}`)
		mounts, _ := hc["Mounts"].([]any)
		m, _ := func() (map[string]any, bool) {
			if len(mounts) != 1 {
				return nil, false
			}
			m, ok := mounts[0].(map[string]any)
			return m, ok
		}()
		opts, _ := m["BindOptions"].(map[string]any)
		if status != http.StatusCreated || m["Source"] != file || m["ReadOnly"] != true || opts["ReadOnlyNonRecursive"] != nil {
			t.Errorf("mount, %s: status %d %s, daemon got %v", ro, status, out, hc["Mounts"])
		}
	}
	if status, _, hc := create(`{"HostConfig":{"Mounts":[{"Type":"bind","Source":"` + certs + `/ca.pem","Target":"/x"}]}}`); status != http.StatusCreated ||
		!strings.Contains(fmt.Sprint(hc["Mounts"]), "ReadOnly:true") {
		t.Errorf("mount in a listed dir: %d %v", status, hc["Mounts"])
	}

	for name, body := range map[string]string{
		"unlisted outside":          `{"HostConfig":{"Binds":["` + host + `/secret:/x:ro"]}}`,
		"listed file's dir":         `{"HostConfig":{"Binds":["` + host + `:/x:ro"]}}`,
		"symlink to unlisted":       `{"HostConfig":{"Binds":["` + c.root + `/tosecret:/x:ro"]}}`,
		"symlink, listed's parent":  `{"HostConfig":{"Binds":["` + c.root + `/tohost/npmrc/..:/x:ro"]}}`,
		"missing in a listed dir":   `{"HostConfig":{"Binds":["` + certs + `/new:/x:ro"]}}`,
		"symlink to nothing":        `{"HostConfig":{"Binds":["` + certs + `/gone:/x:ro"]}}`,
		"mount, symlink to nothing": `{"HostConfig":{"Mounts":[{"Type":"bind","Source":"` + certs + `/gone/x","Target":"/x","ReadOnly":true}]}}`,
		"listed via dotdot outside": `{"HostConfig":{"Binds":["` + certs + `/../secret:/x:ro"]}}`,
		"mount unlisted":            `{"HostConfig":{"Mounts":[{"Type":"bind","Source":"` + host + `/secret","Target":"/x","ReadOnly":true}]}}`,
		"mount symlink unlisted":    `{"HostConfig":{"Mounts":[{"Type":"bind","Source":"` + c.root + `/tosecret","Target":"/x","ReadOnly":true}]}}`,
		"listed, bad option":        `{"HostConfig":{"Binds":["` + file + `:/x:ro,rshared"]}}`,
	} {
		status, out, hc := create(body)
		if status != http.StatusForbidden || !strings.Contains(out, "atelier gate:") || hc != nil {
			t.Errorf("%s: status %d, body %s, daemon got %v; want a refusal", name, status, out, hc)
		}
	}
	if _, out, _ := create(`{"HostConfig":{"Binds":["` + host + `/secret:/x"]}}`); !strings.Contains(out, "outside the task directory and the paths of $ATL_SANDBOX_MOUNTS") {
		t.Errorf("refusal: %s", out)
	}
	if _, out := newGate(t).do("POST", "/v1.45/containers/create", `{"HostConfig":{"Binds":["`+file+`:/x:ro"]}}`); !strings.Contains(out, "is outside the task directory\"") {
		t.Errorf("without a list: %s", out)
	}
}

func TestServeOneGatePerRunDir(t *testing.T) {
	_, upstream := newDaemon(t)
	runDir := filepath.Join(t.TempDir(), "run")
	root := t.TempDir()
	g := &Gate{ID: testID, Root: root, Upstream: upstream}
	if Alive(runDir) {
		t.Fatal("alive before it started")
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Serve(ctx, g, &Control{Slug: "t1", TaskID: 1, Atl: falseAtl}, runDir) }()
	deadline := time.Now().Add(5 * time.Second)
	for !Alive(runDir) {
		if time.Now().After(deadline) {
			t.Fatal("gate never came up")
		}
		time.Sleep(10 * time.Millisecond)
	}
	// A second gate for the same run dir steps aside and leaves the socket alone.
	if err := Serve(context.Background(), &Gate{ID: testID, Root: root, Upstream: upstream}, nil, runDir); err != nil {
		t.Fatalf("second Serve: %v", err)
	}
	if !Alive(runDir) {
		t.Fatal("the second gate took the first one's socket down")
	}
	if code, _, err := Ask(ControlSocketPath(runDir), ControlRequest{Op: OpFetch}, nil, io.Discard, io.Discard, 0); err != nil || code != 1 {
		t.Errorf("control socket of the first gate: exit %d, %v; want false's 1", code, err)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Serve: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not stop")
	}
	for _, sock := range []string{SocketPath(runDir), ControlSocketPath(runDir)} {
		if _, err := os.Stat(sock); !os.IsNotExist(err) {
			t.Errorf("socket %s left behind: %v", sock, err)
		}
	}
}

// TestGatePatternsCompile: the gate's route patterns and refTag compile
// on first use (sync.OnceValue), not at start; a bad one would panic on a
// task's first request instead. All are compiled here.
func TestGatePatternsCompile(t *testing.T) {
	compile := func(name string, re func() *regexp.Regexp) {
		t.Helper()
		defer func() {
			if r := recover(); r != nil {
				t.Errorf("%s: %v", name, r)
			}
		}()
		re()
	}
	for i, rt := range gateRoutes {
		compile(fmt.Sprintf("gateRoutes[%d] (%s)", i, rt.methods), rt.re)
	}
	compile("refTag", refTag)
}

// TestGateNetworkAddresses: a network's bridge is an interface of the host,
// and its subnet a route there. A subnet of public addresses (a resolver's,
// half the internet's) or one that overlaps a route the host has (its LAN,
// a VPN: a more specific one wins) would send the host's own traffic, and
// every container's, into a container of the task. A network's subnets
// must be private and new to the host.
func TestGateNetworkAddresses(t *testing.T) {
	c := newGateWith(t, func(g *Gate) {
		g.HostRoutes = func() ([]netip.Prefix, error) {
			return []netip.Prefix{netip.MustParsePrefix("0.0.0.0/0"), netip.MustParsePrefix("192.168.1.0/24"),
				netip.MustParsePrefix("::/0"), netip.MustParsePrefix("fd7a:115c:a1e0::/48")}, nil
		}
	})
	network := func(ipam string) string { return `{"Name":"atl_abc123_n","Driver":"bridge","IPAM":` + ipam + `}` }
	for _, ipam := range []string{
		`{"Config":[{"Subnet":"8.8.8.0/24"}]}`,
		`{"Config":[{"Subnet":"0.0.0.0/1"}]}`,
		`{"Config":[{"Subnet":"10.1.0.0/24"},{"Subnet":"1.1.1.0/24"}]}`,
		`{"Config":[{"Subnet":"192.168.1.0/25"}]}`, // the host's LAN, its gateway
		`{"Config":[{"Subnet":"192.168.0.0/16"}]}`,
		`{"Config":[{"Subnet":"2000::/3"}]}`,
		`{"Config":[{"Subnet":"::ffff:8.8.8.0/120"}]}`,
		`{"Config":[{"Subnet":"fd7a:115c:a1e0:ab12::/64"}]}`,
		`{"Config":[{"Subnet":"10.1.0.0/24","Gateway":"8.8.8.8"}]}`,
		`{"Config":[{"Subnet":"10.1.0.0/24","IPRange":"8.8.8.0/24"}]}`,
		`{"Config":[{"Subnet":"10.1.0.0/24","AuxiliaryAddresses":{"dns":"8.8.8.8"}}]}`,
		`{"Config":[{"Gateway":"8.8.8.8"}]}`,
		`{"Config":[{"Subnet":"not a subnet"}]}`,
		`{"Config":[{"Subnet":["8.8.8.0/24"]}]}`,
		`{"Config":[{"Subnet":"10.1.0.0/24","subnet":"8.8.8.0/24"}]}`,
		`{"Config":[{"Subnet":"10.1.0.0/24","Other":"x"}]}`,
		`{"Config":{"Subnet":"8.8.8.0/24"}}`,
		`{"Driver":"remote-ipam","Config":[]}`,
		`{"Options":{"x":"y"}}`,
		`{"config":[{"Subnet":"8.8.8.0/24"}]}`,
		`"8.8.8.0/24"`,
	} {
		if status, out := c.do("POST", "/networks/create", network(ipam)); status != http.StatusForbidden {
			t.Errorf("IPAM %s: status %d (%s), want 403", ipam, status, out)
		}
	}
	for _, ipam := range []string{
		`null`,
		`{}`,
		`{"Driver":"default","Config":[],"Options":{}}`,
		`{"Config":[{"Subnet":"10.1.0.0/24","IPRange":"10.1.0.128/25","Gateway":"10.1.0.1","AuxiliaryAddresses":{"a":"10.1.0.2"}}]}`,
		`{"Config":[{"Subnet":"172.28.0.0/16"},{"Subnet":"fd12:3456:789a::/64","Gateway":"fd12:3456:789a::1"}]}`,
		`{"Config":[{"Subnet":"192.168.2.0/24"}]}`,
	} {
		if status, out := c.do("POST", "/networks/create", network(ipam)); status >= 400 {
			t.Errorf("IPAM %s: status %d (%s), want it forwarded", ipam, status, out)
		}
	}
	// A VPN that sends everything through it with two /1 routes (OpenVPN's
	// def1) has, in effect, default routes: they take nothing more than
	// the default route does.
	c = newGateWith(t, func(g *Gate) {
		g.HostRoutes = func() ([]netip.Prefix, error) {
			return []netip.Prefix{netip.MustParsePrefix("0.0.0.0/1"), netip.MustParsePrefix("128.0.0.0/1"),
				netip.MustParsePrefix("::/1"), netip.MustParsePrefix("8000::/1"), netip.MustParsePrefix("10.8.0.0/24")}, nil
		}
	})
	for _, ipam := range []string{`{"Config":[{"Subnet":"10.1.0.0/24"}]}`, `{"Config":[{"Subnet":"fd12:3456:789a::/64"}]}`} {
		if status, out := c.do("POST", "/networks/create", network(ipam)); status >= 400 {
			t.Errorf("IPAM %s with a def1 VPN: status %d (%s), want it forwarded", ipam, status, out)
		}
	}
	if status, _ := c.do("POST", "/networks/create", network(`{"Config":[{"Subnet":"10.8.0.0/25"}]}`)); status != http.StatusForbidden {
		t.Errorf("the VPN's own subnet: status %d, want 403", status)
	}
	// Without the host's routes, no subnet is taken.
	c = newGateWith(t, func(g *Gate) {
		g.HostRoutes = func() ([]netip.Prefix, error) { return nil, errors.New("no /proc") }
	})
	if status, _ := c.do("POST", "/networks/create", network(`{"Config":[{"Subnet":"10.1.0.0/24"}]}`)); status != http.StatusForbidden {
		t.Errorf("subnet without the host's routes: status %d, want 403", status)
	}
	if status, out := c.do("POST", "/networks/create", network(`{}`)); status >= 400 {
		t.Errorf("no subnet without the host's routes: status %d (%s)", status, out)
	}
}
