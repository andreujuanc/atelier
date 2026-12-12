package resource

import (
	"context"
	"crypto/rand"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestParseSize(t *testing.T) {
	for _, c := range []struct {
		in   string
		want int64
	}{
		{"0B", 0},
		{"512", 512},
		{"1kB", 1000},
		{"1KB", 1000},
		{"12.3MB", 12300000},
		{"1.5GB", 1500000000},
		{"1.1GiB", 1181116006},
		{"256MiB", 256 << 20},
		{"438 MB", 438000000},
		{" 20MB (virtual 400MB) ", 20000000},
		{"2TB", 2e12},
		{"N/A", -1},
		{"--", -1},
		{"", -1},
		{"-1MB", -1},
		{"12XB", -1},
		{"1e400GB", -1},
		{"99999999999PB", -1},
		{"MB", -1},
	} {
		if got := parseSize(c.in); got != c.want {
			t.Errorf("parseSize(%q) = %d, want %d", c.in, got, c.want)
		}
	}
}

func TestParseStats(t *testing.T) {
	at := time.Unix(1, 0)
	id1, id2, id3 := hexID("c1"), hexID("c2"), hexID("c3")
	out := strings.Join([]string{
		`{"CPUPerc":"12.50%","Container":"` + id1 + `","ID":"` + id1 + `","MemUsage":"1GiB / 16GiB","PIDs":"41"}`,
		`{"CPUPerc":"--","Container":"` + id2 + `","ID":"` + id2[:12] + `","MemUsage":"-- / --","PIDs":"--"}`, // stopped meanwhile; short ID
		`{"CPUPerc":"NaN%","Container":"` + id3 + `","ID":"` + id3 + `","MemUsage":"garbage","PIDs":"x"}`,
		`{"CPUPerc":"1%","Container":"atl-x","ID":"abc"}`, // no full ID
		`{"CPUPerc":"1%","Container":"` + id1,             // truncated
		``,
		`not json`,
	}, "\n")
	stats, err := parseStats(out, at)
	if err == nil || !strings.Contains(err.Error(), "3 unreadable") {
		t.Errorf("err = %v", err)
	}
	want := map[string]Stats{
		id1: {CPU: 12.5, Mem: 1 << 30, MemLimit: 16 << 30, PIDs: 41, At: at},
		id2: {At: at},
		id3: {At: at},
	}
	if !maps.Equal(stats, want) {
		t.Errorf("stats = %+v, want %+v", stats, want)
	}
	if stats, err := parseStats("", at); len(stats) != 0 || err != nil {
		t.Errorf("empty answer = %v, %v", stats, err)
	}
}

func TestParseDf(t *testing.T) {
	c1 := hexID("c1")
	for _, c := range []struct {
		name       string
		out        string
		containers map[string]int64
		volumes    map[string]int64
		err        string
	}{
		{
			name: "verbose",
			out: `{"BuildCache":[],"Containers":[{"ID":"` + c1[:12] + `","Size":"1.2MB"},{"ID":"x","Size":"N/A"},{"ID":"","Size":"1B"}],` +
				`"Images":[{"ID":"i","Size":"1GB"}],"Volumes":[{"Name":"v","Size":"850MB"},{"Name":"w","Size":"N/A"}]}`,
			containers: map[string]int64{c1[:12]: 1200000},
			volumes:    map[string]int64{"v": 850000000},
		},
		{
			name:       "one object a line",
			out:        `{"Containers":[{"ID":"a","Size":"1kB"}]}` + "\n" + `{"Volumes":[{"Name":"v","Size":"2kB"}]}`,
			containers: map[string]int64{"a": 1000},
			volumes:    map[string]int64{"v": 2000},
		},
		{
			name:       "empty lists",
			out:        `{"Containers":null,"Volumes":[],"Images":[]}`,
			containers: map[string]int64{},
			volumes:    map[string]int64{},
		},
		{
			name:       "a line cut",
			out:        `{"Containers":[{"ID":"a","Size":"1kB"}]}` + "\n" + `{"Volumes":[{"Name":"v","Si`,
			containers: map[string]int64{"a": 1000},
			volumes:    map[string]int64{},
			err:        "1 unreadable",
		},
		{name: "not verbose", out: `{"Active":"1","Reclaimable":"0B","Size":"1GB","TotalCount":"2","Type":"Images"}`, err: "unexpected answer"},
		{name: "cut", out: `{"Containers":[{"ID":"a"`, err: "unexpected answer"},
		{name: "empty", out: "", err: "empty answer"},
		{name: "array", out: "[]", err: "unexpected answer"},
		{name: "null", out: "null", err: "unexpected answer"},
		{name: "table", out: "TYPE  TOTAL  ACTIVE\nImages  3  1", err: "unexpected answer"},
	} {
		t.Run(c.name, func(t *testing.T) {
			cs, vs, err := parseDf(c.out)
			if (err == nil) != (c.err == "") || (err != nil && !strings.Contains(err.Error(), c.err)) {
				t.Errorf("err = %v, want %q", err, c.err)
			}
			if c.containers != nil && (!maps.Equal(cs, c.containers) || !maps.Equal(vs, c.volumes)) {
				t.Errorf("= %v, %v, want %v, %v", cs, vs, c.containers, c.volumes)
			}
		})
	}
}

func TestParseInfo(t *testing.T) {
	if n, m, err := parseInfo("8 17179869184\n"); n != 8 || m != 16<<30 || err != nil {
		t.Errorf("parseInfo = %d, %d, %v", n, m, err)
	}
	for _, out := range []string{"", "8", "8 x", "x 1", "0 1", "8 0", "8 1 2", "<no value> <no value>", strings.Repeat("9", 300) + " 1"} {
		if _, _, err := parseInfo(out); err == nil {
			t.Errorf("parseInfo(%.20q) = nil error", out)
		}
	}
}

func TestParseListed(t *testing.T) {
	id := hexID("c1")
	ls, err := parseListed("ps", id+"\tapi-aaaaaa\n"+id[:12]+"\tx\n\n"+hexID("c2")+"\n"+"zz"+id[2:]+"\ty", true)
	if err == nil || !strings.Contains(err.Error(), "2 unreadable") {
		t.Errorf("err = %v", err)
	}
	if len(ls) != 2 || ls[0] != (listed{id, "api-aaaaaa"}) || ls[1] != (listed{hexID("c2"), ""}) {
		t.Errorf("ls = %+v", ls)
	}
	ls, err = parseListed("volume ls", "named\t\nanon\tt-1\nwith space\tx", false)
	if err == nil || len(ls) != 2 || ls[1] != (listed{"anon", "t-1"}) {
		t.Errorf("volumes = %+v, %v", ls, err)
	}
}

func TestParseImageList(t *testing.T) {
	a, b := "sha256:"+hexID("e1"), hexID("e2")
	ls, err := parseImageList(a + "\tpostgres:16\n" + a + "\t<none>:<none>\n" + b + "\n" + "sha256:abc\tx:1\n" + a + "\tfoo:<none>")
	if err == nil || !strings.Contains(err.Error(), "1 unreadable") {
		t.Errorf("err = %v", err)
	}
	want := []imageListed{{a, "postgres:16"}, {a, ""}, {b, ""}, {a, ""}}
	if len(ls) != len(want) {
		t.Fatalf("ls = %+v", ls)
	}
	for i := range want {
		if ls[i] != want[i] {
			t.Errorf("ls[%d] = %+v, want %+v", i, ls[i], want[i])
		}
	}
}

func TestParseInspect(t *testing.T) {
	id := hexID("c1")
	cs, err := parseContainers(`{"Id":"` + id + `","Name":"/atl-x","Image":"sha256:i","Created":"bad","State":{"Running":true},` +
		`"Config":null,"Mounts":[{"Type":"volume","Name":"v"},{"Type":"bind","Source":"/x"},{"Type":"volume","Name":""}]}` + "\n" +
		`{"Id":"short"}` + "\n" + `{"Id":"` + id)
	if err == nil || !strings.Contains(err.Error(), "2 unreadable") {
		t.Errorf("err = %v", err)
	}
	if len(cs) != 1 || cs[0].Name != "atl-x" || cs[0].State != "running" || !cs[0].Created.IsZero() || len(cs[0].Mounts) != 1 || cs[0].Labels != nil || cs[0].Size != -1 {
		t.Errorf("containers = %+v", cs)
	}
	is, err := parseImages(`{"Id":"sha256:` + hexID("e1") + `","RepoTags":["docker.io/library/postgres:16","<none>:<none>"],"Created":"2026-01-02T03:04:05.123Z"}` + "\n" +
		`{"Id":"sha256:` + hexID("e2") + `","RepoTags":null,"Size":5,"Config":{"Labels":{"a":"b"}}}`)
	if err != nil || len(is) != 2 {
		t.Fatalf("images = %+v, %v", is, err)
	}
	if is[0].Size != -1 || len(is[0].Refs) != 1 || is[0].Refs[0] != "postgres:16" || is[0].Created.IsZero() {
		t.Errorf("image 0 = %+v", is[0])
	}
	if is[1].Size != 5 || len(is[1].Refs) != 0 || is[1].Labels["a"] != "b" {
		t.Errorf("image 1 = %+v", is[1])
	}
	vs, err := parseVolumes(`{"Name":"` + hexID("d1") + `","Labels":null}` + "\n" + `{"Name":"n","Labels":{"com.docker.volume.anonymous":""}}` + "\n" +
		`{"Name":"named","Labels":{"atelier.task":"t"}}` + "\n" + `{"Name":""}`)
	if err == nil || len(vs) != 3 || !vs[0].Anonymous || !vs[1].Anonymous || vs[2].Anonymous {
		t.Errorf("volumes = %+v, %v", vs, err)
	}
	ns, err := parseNetworks(`{"Id":"` + hexID("a1") + `","Name":"n","Labels":{}}` + "\n" + `[]`)
	if err == nil || len(ns) != 1 || ns[0].Name != "n" {
		t.Errorf("networks = %+v, %v", ns, err)
	}
}

func TestBytes(t *testing.T) {
	for _, c := range []struct {
		n    int64
		want string
	}{
		{-1, "?"},
		{0, "0B"},
		{999, "999B"},
		{1000, "1.0K"},
		{9.5 * 1024, "9.5K"},
		{280 << 20, "280M"},
		{1023 << 20, "1.0G"},
		{1503238554, "1.4G"},
		{16 << 30, "16G"},
		{438e6, "418M"},
		{5 << 40, "5.0T"},
		{1 << 62, "4.0E"},
	} {
		if got := Bytes(c.n); got != c.want {
			t.Errorf("Bytes(%d) = %q, want %q", c.n, got, c.want)
		}
	}
}

func TestDirSize(t *testing.T) {
	dir := t.TempDir()
	wt := filepath.Join(dir, "wt")
	write := func(p string, n int) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, noise(n), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(wt, "a"), 64<<10)
	write(filepath.Join(wt, "sub", "b"), 64<<10)
	write(filepath.Join(wt, ".git"), 1)                // the worktree's .git file: skipped
	write(filepath.Join(dir, "outside", "big"), 4<<20) // only a symlink points here
	write(filepath.Join(wt, "sub", ".git"), 64<<10)    // a .git below the top: counted
	if err := os.Symlink(filepath.Join(dir, "outside"), filepath.Join(wt, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(wt, "a"), filepath.Join(wt, "sub", "a-again")); err != nil {
		t.Fatal(err)
	}
	n, partial, err := DirSize(context.Background(), wt+"/")
	if err != nil || partial {
		t.Fatalf("DirSize = %d, %v, %v", n, partial, err)
	}
	// Three files of 64K (the hard link once), the directories and the
	// symlink: well under the 4M the symlink points to.
	if n < 3*64<<10 || n > 3*64<<10+64<<10 {
		t.Errorf("DirSize = %d, want about %d", n, 3*64<<10)
	}

	// What cannot be read makes it partial; the rest is counted.
	if os.Geteuid() != 0 {
		locked := filepath.Join(wt, "locked")
		write(filepath.Join(locked, "c"), 64<<10)
		if err := os.Chmod(locked, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.Chmod(locked, 0o755) })
		m, partial, err := DirSize(context.Background(), wt)
		if err != nil || !partial || m < n {
			t.Errorf("with an unreadable dir = %d, %v, %v (was %d)", m, partial, err, n)
		}
	}

	if _, _, err := DirSize(context.Background(), filepath.Join(dir, "gone")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("DirSize of a missing path = %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, partial, err := DirSize(ctx, wt); !partial || !errors.Is(err, context.Canceled) {
		t.Errorf("DirSize cancelled = %v, %v", partial, err)
	}
}

// noise is n random bytes, which no file system compresses.
func noise(n int) []byte {
	b := make([]byte, n)
	rand.Read(b)
	return b
}
