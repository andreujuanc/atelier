package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestNoOriginRepo: a repo with no origin remote branches from its local
// branches (atl new, atl repo add) and cannot be pushed or fetched.
func TestNoOriginRepo(t *testing.T) {
	root := setup(t)
	t.Setenv("ATL_TASK", "")
	solo := filepath.Join(root, "repos", "solo")
	if err := os.MkdirAll(solo, 0o755); err != nil {
		t.Fatal(err)
	}
	git(t, solo, "init", "-q", "-b", "main")
	git(t, solo, "commit", "-q", "--allow-empty", "-m", "init")
	git(t, solo, "branch", "side")

	code, out, errs := atl(t, "new", "local work", "--repo", "solo")
	if code != 0 || out != "local-work\t"+filepath.Join(root, "tasks", "local-work")+"\n" {
		t.Fatalf("new: %d %q %s", code, out, errs)
	}
	if !strings.Contains(errs, "warning: repo solo has no origin remote; branching from local main (") || strings.Contains(errs, "fetching") {
		t.Fatalf("new stderr: %s", errs)
	}
	if code, out, _ := atl(t, "show", "local-work"); code != 0 ||
		!strings.Contains(out, "    base main (local branch; the repo has no origin remote)\n") {
		t.Fatalf("show text:\n%s", out)
	}
	code, out, errs = atl(t, "show", "local-work", "--json")
	var d struct {
		Repos []struct {
			BaseBranch string `json:"base_branch"`
			BaseLocal  bool   `json:"base_local"`
		} `json:"repos"`
	}
	if code != 0 || json.Unmarshal([]byte(out), &d) != nil || len(d.Repos) != 1 || d.Repos[0].BaseBranch != "main" || !d.Repos[0].BaseLocal {
		t.Fatalf("show --json: %d %s %s", code, out, errs)
	}

	// --base: a local branch; one the repo lacks fails.
	if code, _, errs := atl(t, "new", "on side", "--repo", "solo", "--base", "side"); code != 0 ||
		!strings.Contains(errs, "branching from local side (") {
		t.Fatalf("new --base side: %d %s", code, errs)
	}
	if code, _, errs := atl(t, "new", "nowhere", "--repo", "solo", "--base", "nope"); code != 1 ||
		!strings.Contains(errs, `repo solo has no origin remote and no local branch "nope"`) {
		t.Fatalf("new --base nope: %d %s", code, errs)
	}

	// atl repo add: the same, next to a repo with an origin.
	if code, _, errs := atl(t, "new", "mixed", "--repo", "api"); code != 0 {
		t.Fatalf("new mixed: %d %s", code, errs)
	}
	code, out, errs = atl(t, "repo", "add", "mixed", "solo")
	if code != 0 || out != "mixed\tsolo\trw\t"+filepath.Join(root, "tasks", "mixed", "solo")+"\n" ||
		strings.Count(errs, "warning: repo solo has no origin remote; branching from local main (") != 1 {
		t.Fatalf("add: %d %q %s", code, out, errs)
	}

	// push and fetch say what is missing.
	code, out, _ = atl(t, "push", "local-work")
	if code != 1 || out != "solo\tfailed: repo solo has no origin remote; add one (git remote add origin <url>) to push, then run `atl repo pin solo` on the host\n" {
		t.Fatalf("push: %d %q", code, out)
	}
	code, out, _ = atl(t, "fetch", "mixed")
	if code != 1 || out != "api\tfetched\nsolo\tfailed: repo solo has no origin remote; add one (git remote add origin <url>) to fetch, then run `atl repo pin solo` on the host\n" {
		t.Fatalf("fetch: %d %q", code, out)
	}

	// An origin added afterwards is refused until accepted with atl repo pin.
	bare := filepath.Join(root, "solo.git")
	git(t, root, "init", "-q", "--bare", bare)
	git(t, solo, "remote", "add", "origin", bare)
	appeared := "repo solo: its config now has origin " + bare + ", but atl pinned it as having none; run `atl repo pin solo` on the host to accept it"
	if code, out, _ := atl(t, "push", "local-work"); code != 1 || out != "solo\tfailed: "+appeared+"\n" {
		t.Fatalf("push with a new origin: %d %q", code, out)
	}
	if code, _, errs := atl(t, "new", "again", "--repo", "solo"); code != 1 || !strings.Contains(errs, appeared) {
		t.Fatalf("new with a new origin: %d %s", code, errs)
	}
	if code, out, errs := atl(t, "repo", "pin", "solo"); code != 0 || out != "solo: pinned "+bare+" (was none)\n" {
		t.Fatalf("repo pin: %d %q %s", code, out, errs)
	}
	if code, out, errs := atl(t, "push", "local-work"); code != 0 || out != "solo\tpushed\n" {
		t.Fatalf("push after repo pin: %d %q %s", code, out, errs)
	}
}
