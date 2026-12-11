package resource

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
)

// fakeDocker is a docker CLI with canned objects: it answers the ls,
// inspect, stats, system df and info calls a Scanner makes, as docker
// does, and logs every argv.
type fakeDocker struct {
	mu                                    sync.Mutex
	calls                                 [][]string
	containers, networks, volumes, images []fakeObj
	stats                                 map[string]string // docker stats line, by container ID
	df, info                              string
	fail                                  map[string]error          // by command (cmdKey)
	out                                   map[string]string         // an answer in place of the canned one, by command
	failIf                                func(args []string) error // if not nil, its error fails the call
	block                                 chan struct{}             // if not nil, every call waits for it
}

// fakeObj is a Docker object of a fakeDocker.
type fakeObj struct {
	id     string
	labels map[string]string
	refs   []string // image
	line   string   // its docker inspect --format '{{json .}}' line
}

// hexID is a full ID made of p repeated.
func hexID(p string) string { return strings.Repeat(p, 64/len(p)+1)[:64] }

func jsonLine(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}

func fakeContainer(id, name, state, imageID, ref string, labels map[string]string, mounts ...string) fakeObj {
	var ms []map[string]string
	for _, m := range mounts {
		ms = append(ms, map[string]string{"Type": "volume", "Name": m, "Destination": "/data"})
	}
	ms = append(ms, map[string]string{"Type": "bind", "Source": "/home/x", "Destination": "/x"})
	return fakeObj{id: id, labels: labels, line: jsonLine(map[string]any{
		"Id": id, "Name": "/" + name, "Image": imageID, "Created": "2026-12-01T10:00:00.123456789Z",
		"State":  map[string]any{"Status": state, "Running": state == "running"},
		"Config": map[string]any{"Image": ref, "Labels": labels},
		"Mounts": ms,
	})}
}

func fakeNetwork(id, name string, labels map[string]string) fakeObj {
	return fakeObj{id: id, labels: labels, line: jsonLine(map[string]any{"Id": id, "Name": name, "Created": "2026-12-01T10:00:00Z", "Labels": labels})}
}

func fakeVolume(name string, labels map[string]string) fakeObj {
	return fakeObj{id: name, labels: labels, line: jsonLine(map[string]any{"Name": name, "CreatedAt": "2026-12-01T10:00:00Z", "Labels": labels, "Driver": "local"})}
}

func fakeImage(id string, size int64, labels map[string]string, refs ...string) fakeObj {
	return fakeObj{id: id, labels: labels, refs: refs, line: jsonLine(map[string]any{
		"Id": id, "RepoTags": refs, "Created": "2026-11-01T10:00:00Z", "Size": size,
		"Config": map[string]any{"Labels": labels},
	})}
}

// cmdKey names the docker command of args: "ps", "container inspect",
// "image ls", "stats", "system df", "info", ...
func cmdKey(args []string) string {
	switch args[0] {
	case "container", "network", "volume", "image", "system":
		if len(args) > 1 {
			return args[0] + " " + args[1]
		}
	}
	return args[0]
}

// after returns what follows the value of flag in args.
func after(args []string, flag string) []string {
	i := slices.Index(args, flag)
	if i < 0 || i+2 > len(args) {
		return nil
	}
	return args[i+2:]
}

// filterLabel returns the label of args' --filter label=<label>.
func filterLabel(args []string) (string, bool) {
	i := slices.Index(args, "--filter")
	if i < 0 || i+1 >= len(args) {
		return "", false
	}
	return strings.CutPrefix(args[i+1], "label=")
}

func (d *fakeDocker) run(ctx context.Context, args ...string) (string, error) {
	d.mu.Lock()
	d.calls = append(d.calls, slices.Clone(args))
	block := d.block
	d.mu.Unlock()
	if block != nil {
		select {
		case <-block:
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	key := cmdKey(args)
	if err := d.fail[key]; err != nil {
		return "", err
	}
	if d.failIf != nil {
		if err := d.failIf(args); err != nil {
			return "", err
		}
	}
	if out, ok := d.out[key]; ok {
		return out, nil
	}
	listLabelled := func(objs []fakeObj) string {
		label, _ := filterLabel(args)
		var ls []string
		for _, o := range objs {
			if v, ok := o.labels[label]; ok {
				ls = append(ls, o.id+"\t"+v)
			}
		}
		return strings.Join(ls, "\n")
	}
	inspect := func(kind string, objs []fakeObj) (string, error) {
		var ls []string
		for _, id := range after(args, "--format") {
			i := slices.IndexFunc(objs, func(o fakeObj) bool { return o.id == id })
			if i < 0 {
				return "", errors.New("docker " + args[0] + ": Error: No such " + kind + ": " + id)
			}
			ls = append(ls, objs[i].line)
		}
		return strings.Join(ls, "\n"), nil
	}
	switch key {
	case "ps":
		return listLabelled(d.containers), nil
	case "container inspect":
		return inspect("container", d.containers)
	case "network ls":
		return listLabelled(d.networks), nil
	case "network inspect":
		return inspect("network", d.networks)
	case "volume ls":
		var ls []string
		for _, v := range d.volumes {
			ls = append(ls, v.id+"\t"+v.labels["atelier.task"])
		}
		return strings.Join(ls, "\n"), nil
	case "volume inspect":
		return inspect("volume", d.volumes)
	case "image ls":
		var ls []string
		label, filtered := filterLabel(args)
		for _, i := range d.images {
			if filtered {
				if _, ok := i.labels[label]; ok {
					ls = append(ls, i.id)
				}
				continue
			}
			if len(i.refs) == 0 {
				ls = append(ls, i.id+"\t<none>:<none>")
			}
			for _, r := range i.refs {
				ls = append(ls, i.id+"\t"+r)
			}
		}
		return strings.Join(ls, "\n"), nil
	case "image inspect":
		return inspect("image", d.images)
	case "stats":
		var ls []string
		for _, id := range after(args, "--format") {
			line, ok := d.stats[id]
			if !ok {
				return "", errors.New("docker stats: Error response from daemon: No such container: " + id)
			}
			ls = append(ls, line)
		}
		return strings.Join(ls, "\n"), nil
	case "system df":
		return d.df, nil
	case "info":
		return d.info, nil
	}
	return "", errors.New("docker " + args[0] + ": unknown command")
}

// ran returns the calls whose command is key.
func (d *fakeDocker) ran(key string) [][]string {
	d.mu.Lock()
	defer d.mu.Unlock()
	var calls [][]string
	for _, c := range d.calls {
		if cmdKey(c) == key {
			calls = append(calls, c)
		}
	}
	return calls
}

func (d *fakeDocker) ncalls() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.calls)
}
