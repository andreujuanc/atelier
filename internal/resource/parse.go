package resource

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/andreujuanc/atelier/internal/sandbox"
)

// The docker answers are read leniently: a line that cannot be read is
// skipped and counted in the error, and the lines around it are kept, so a
// truncated or odd answer still shows what it can.

// errUnreadable is the error for n lines of docker's answer to what that
// could not be read.
func errUnreadable(what string, n int) error {
	if n == 0 {
		return nil
	}
	return fmt.Errorf("docker %s: %d unreadable line(s)", what, n)
}

// fullID reports whether s is a full Docker object ID: 64 hex digits.
func fullID(s string) bool {
	if len(s) != 64 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

// lines are the non-blank lines of out, trimmed.
func lines(out string) []string {
	var ls []string
	for _, l := range strings.Split(out, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			ls = append(ls, l)
		}
	}
	return ls
}

// listed is one line of a docker ls with the format "<id>\t<label>": an
// object and the value of one of its labels ("" when it has none).
type listed struct{ id, label string }

// parseListed reads the lines of a docker ls answer ("<id>[\t<label>...]").
// With full, an id must be a full ID (containers, networks); otherwise any
// name without blanks goes (volumes).
func parseListed(what, out string, full bool) ([]listed, error) {
	var ls []listed
	bad := 0
	for _, l := range lines(out) {
		f := strings.Split(l, "\t")
		id := strings.TrimSpace(f[0])
		if id == "" || strings.ContainsAny(id, " \t") || (full && !fullID(id)) {
			bad++
			continue
		}
		e := listed{id: id}
		if len(f) > 1 {
			e.label = strings.TrimSpace(f[1])
		}
		ls = append(ls, e)
	}
	return ls, errUnreadable(what, bad)
}

// imageListed is a line of docker image ls ("<ID>\t<repository>:<tag>").
type imageListed struct{ id, ref string }

// parseImageList reads docker image ls --no-trunc's lines ("<ID>" or
// "<ID>\t<repository>:<tag>"). A ref of "<none>:<none>" or with a "<none>"
// part is "".
func parseImageList(out string) ([]imageListed, error) {
	var ls []imageListed
	bad := 0
	for _, l := range lines(out) {
		id, ref, _ := strings.Cut(l, "\t")
		id, ref = strings.TrimSpace(id), strings.TrimSpace(ref)
		if !fullID(strings.TrimPrefix(id, "sha256:")) {
			bad++
			continue
		}
		if strings.Contains(ref, "<none>") {
			ref = ""
		}
		ls = append(ls, imageListed{id, ref})
	}
	return ls, errUnreadable("image ls", bad)
}

// containerJSON is what is read of docker container inspect's {{json .}}.
type containerJSON struct {
	ID      string `json:"Id"`
	Name    string
	Image   string
	Created string
	State   struct {
		Status  string
		Running bool
	}
	Config struct {
		Image  string
		Labels map[string]string
	}
	Mounts []struct {
		Type, Name string
	}
}

// parseContainers reads docker container inspect --format '{{json .}}':
// one JSON object per line.
func parseContainers(out string) ([]RawObject, error) {
	var objs []RawObject
	bad := 0
	for _, l := range lines(out) {
		var c containerJSON
		if json.Unmarshal([]byte(l), &c) != nil || !fullID(c.ID) {
			bad++
			continue
		}
		o := Object{
			Kind:    KindContainer,
			ID:      c.ID,
			Name:    strings.TrimPrefix(c.Name, "/"),
			State:   c.State.Status,
			ImageID: c.Image,
			Image:   c.Config.Image,
			Created: parseTime(c.Created),
			Size:    -1,
		}
		if o.State == "" && c.State.Running {
			o.State = "running"
		}
		for _, m := range c.Mounts {
			if m.Type == "volume" && m.Name != "" {
				o.Mounts = append(o.Mounts, m.Name)
			}
		}
		objs = append(objs, RawObject{o, c.Config.Labels})
	}
	return objs, errUnreadable("container inspect", bad)
}

// parseNetworks reads docker network inspect --format '{{json .}}'.
func parseNetworks(out string) ([]RawObject, error) {
	var objs []RawObject
	bad := 0
	for _, l := range lines(out) {
		var n struct {
			ID      string `json:"Id"`
			Name    string
			Created string
			Labels  map[string]string
		}
		if json.Unmarshal([]byte(l), &n) != nil || !fullID(n.ID) {
			bad++
			continue
		}
		objs = append(objs, RawObject{Object{Kind: KindNetwork, ID: n.ID, Name: n.Name, Created: parseTime(n.Created), Size: -1}, n.Labels})
	}
	return objs, errUnreadable("network inspect", bad)
}

// anonymousLabel is the label docker (23 and later) gives the volumes it
// makes up for a container.
const anonymousLabel = sandbox.AnonymousVolumeLabel

// anonymousVolume reports whether Docker made the volume name up for a
// container: it has anonymousLabel, or its name is a full ID (docker
// before 23). It is sandbox.AnonymousVolume, the check level 3's
// sandbox.RemoveVolumes makes too.
func anonymousVolume(name string, labels map[string]string) bool {
	return sandbox.AnonymousVolume(name, labels)
}

// AnonymousVolume reports whether Docker made up the name of volume name,
// with labels, for a container (anonymousVolume): the only volume with no
// task label the inventory attributes to a task, by a mount or the ledger.
func AnonymousVolume(name string, labels map[string]string) bool {
	return anonymousVolume(name, labels)
}

// parseVolumes reads docker volume inspect --format '{{json .}}'.
func parseVolumes(out string) ([]RawObject, error) {
	var objs []RawObject
	bad := 0
	for _, l := range lines(out) {
		var v struct {
			Name      string
			CreatedAt string
			Labels    map[string]string
		}
		if json.Unmarshal([]byte(l), &v) != nil || v.Name == "" {
			bad++
			continue
		}
		o := Object{Kind: KindVolume, ID: v.Name, Name: v.Name, Created: parseTime(v.CreatedAt), Size: -1, Anonymous: anonymousVolume(v.Name, v.Labels)}
		objs = append(objs, RawObject{o, v.Labels})
	}
	return objs, errUnreadable("volume inspect", bad)
}

// parseImages reads docker image inspect --format '{{json .}}'. An image
// with no Size is of unknown size.
func parseImages(out string) ([]RawObject, error) {
	var objs []RawObject
	bad := 0
	for _, l := range lines(out) {
		var i struct {
			ID       string `json:"Id"`
			RepoTags []string
			Created  string
			Size     *int64
			Config   struct {
				Labels map[string]string
			}
		}
		if json.Unmarshal([]byte(l), &i) != nil || !fullID(strings.TrimPrefix(i.ID, "sha256:")) {
			bad++
			continue
		}
		o := Object{Kind: KindImage, ID: i.ID, Created: parseTime(i.Created), Size: -1}
		if i.Size != nil && *i.Size >= 0 {
			o.Size = *i.Size
		}
		for _, t := range i.RepoTags {
			if t != "" && !strings.Contains(t, "<none>") {
				o.Refs = append(o.Refs, familiar(t))
			}
		}
		objs = append(objs, RawObject{o, i.Config.Labels})
	}
	return objs, errUnreadable("image inspect", bad)
}

// parseStats reads docker stats --no-stream --no-trunc --format
// '{{json .}}', by full container ID. A value docker shows as "--" (a
// container that stopped meanwhile) is 0.
func parseStats(out string, at time.Time) (map[string]Stats, error) {
	stats := map[string]Stats{}
	bad := 0
	for _, l := range lines(out) {
		var s struct {
			ID, Container, CPUPerc, MemUsage, PIDs string
		}
		if json.Unmarshal([]byte(l), &s) != nil {
			bad++
			continue
		}
		id := s.ID
		if !fullID(id) {
			id = s.Container
		}
		if !fullID(id) {
			bad++
			continue
		}
		st := Stats{At: at}
		st.CPU, _ = strconv.ParseFloat(strings.TrimSuffix(strings.TrimSpace(s.CPUPerc), "%"), 64)
		if math.IsNaN(st.CPU) || math.IsInf(st.CPU, 0) || st.CPU < 0 {
			st.CPU = 0
		}
		used, limit, _ := strings.Cut(s.MemUsage, "/")
		st.Mem = max(parseSize(used), 0)
		st.MemLimit = max(parseSize(limit), 0)
		st.PIDs, _ = strconv.Atoi(strings.TrimSpace(s.PIDs))
		stats[id] = st
	}
	return stats, errUnreadable("stats", bad)
}

// parseDf reads docker system df -v --format '{{json .}}': one JSON object
// with the arrays Images, Containers, Volumes and BuildCache, of which the
// containers' writable layers (by ID, which docker may shorten to 12
// digits) and the volumes' sizes (by name) are kept. A size docker does
// not know ("N/A", a volume of another driver) is left out. Several lines,
// one object each, are read as one.
func parseDf(out string) (containers, volumes map[string]int64, err error) {
	containers, volumes = map[string]int64{}, map[string]int64{}
	ls := lines(out)
	if len(ls) == 0 {
		return nil, nil, errors.New("docker system df: empty answer")
	}
	bad, read := 0, 0
	for _, l := range ls {
		var df struct {
			Containers []struct{ ID, Size string }
			Volumes    []struct{ Name, Size string }
		}
		if json.Unmarshal([]byte(l), &df) != nil {
			bad++
			continue
		}
		if df.Containers == nil && df.Volumes == nil && !strings.Contains(l, `"Containers"`) && !strings.Contains(l, `"Volumes"`) {
			bad++ // not the verbose answer
			continue
		}
		read++
		for _, c := range df.Containers {
			if n := parseSize(c.Size); n >= 0 && c.ID != "" {
				containers[c.ID] = n
			}
		}
		for _, v := range df.Volumes {
			if n := parseSize(v.Size); n >= 0 && v.Name != "" {
				volumes[v.Name] = n
			}
		}
	}
	if read == 0 {
		return nil, nil, errors.New("docker system df: unexpected answer")
	}
	return containers, volumes, errUnreadable("system df", bad)
}

// parseInfo reads docker info --format '{{.NCPU}} {{.MemTotal}}'.
func parseInfo(out string) (int, int64, error) {
	if f := strings.Fields(out); len(f) == 2 {
		ncpu, err1 := strconv.Atoi(f[0])
		mem, err2 := strconv.ParseInt(f[1], 10, 64)
		if err1 == nil && err2 == nil && ncpu > 0 && mem > 0 {
			return ncpu, mem, nil
		}
	}
	return 0, 0, fmt.Errorf("docker info: unexpected answer %q", truncate(out, 80))
}

// sizeUnits are the units of docker's sizes: decimal ones (HumanSize:
// "12.3MB", "1kB") and binary ones (BytesSize: "1.1GiB"), in any case.
var sizeUnits = map[string]float64{
	"": 1, "b": 1,
	"k": 1e3, "kb": 1e3, "m": 1e6, "mb": 1e6, "g": 1e9, "gb": 1e9, "t": 1e12, "tb": 1e12, "p": 1e15, "pb": 1e15,
	"kib": 1 << 10, "mib": 1 << 20, "gib": 1 << 30, "tib": 1 << 40, "pib": 1 << 50,
}

// parseSize reads a size as docker prints it ("0B", "12.3MB", "1.1GiB",
// "438 MB", "1.2MB (virtual 3GB)"), -1 when it cannot ("N/A", "--", "").
func parseSize(s string) int64 {
	s = strings.TrimSpace(s)
	if i := strings.Index(s, " ("); i >= 0 {
		s = s[:i]
	}
	i := strings.IndexFunc(s, func(r rune) bool { return (r < '0' || r > '9') && r != '.' })
	if i < 0 {
		i = len(s)
	}
	num, unit := s[:i], strings.ToLower(strings.TrimSpace(s[i:]))
	v, err := strconv.ParseFloat(num, 64)
	mul, ok := sizeUnits[unit]
	if err != nil || !ok || v < 0 || math.IsInf(v, 0) || v*mul > math.MaxInt64/2 {
		return -1
	}
	return int64(math.Round(v * mul))
}

// parseTime reads docker's RFC 3339 times; zero when it cannot (or for
// docker's "0001-01-01T00:00:00Z").
func parseTime(s string) time.Time {
	t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(s))
	if err != nil || t.Year() <= 1 {
		return time.Time{}
	}
	return t
}

// familiar is ref as docker prints it: without the default domain and
// library/ ("docker.io/library/postgres:16" is "postgres:16").
func familiar(ref string) string {
	if r, ok := strings.CutPrefix(ref, "docker.io/library/"); ok {
		return r
	}
	if r, ok := strings.CutPrefix(ref, "docker.io/"); ok {
		return r
	}
	return ref
}

// repository is ref without its tag and digest.
func repository(ref string) string {
	ref, _, _ = strings.Cut(ref, "@")
	if i := strings.LastIndexByte(ref, ':'); i > strings.LastIndexByte(ref, '/') {
		ref = ref[:i]
	}
	return ref
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
