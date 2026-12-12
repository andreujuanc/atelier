package app

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/andreujuanc/atelier/internal/sandbox"
	"github.com/andreujuanc/atelier/internal/store"
)

// readOnlyDocker are the docker commands (resCmd) the inventory, the
// seeding and atl res logs and shell may run: none changes anything.
var readOnlyDocker = []string{
	"ps", "container inspect", "network ls", "network inspect", "volume ls", "volume inspect",
	"image ls", "image inspect", "stats", "system df", "info", "version",
}

// TestResourceLogsAndShell: atl res logs and shell get the command line of
// a container of the inventory, by its full ID: docker logs with its tail,
// and a shell (the task container's through sandbox.ExecArgv, in the task
// dir; root with -u 0). Anything else is refused: not a container, not of
// this workspace, not running, from inside a task container. Finding them
// runs only docker commands that read.
func TestResourceLogsAndShell(t *testing.T) {
	f := newResFixture(t)
	ctx := context.Background()
	agent := sandbox.ContainerName(f.alphaID)

	logs, err := f.app.ResourceLogs(ctx, "atl_alpha-db-1", false, DefaultLogTail)
	if want := []string{"docker", "logs", "--tail", "200", resCDB}; err != nil || !slices.Equal(logs, want) {
		t.Errorf("logs = %q, %v; want %q", logs, err, want)
	}
	logs, err = f.app.ResourceLogs(ctx, resCAgent[:12], true, 5)
	if want := []string{"docker", "logs", "--follow", "--tail", "5", resCAgent}; err != nil || !slices.Equal(logs, want) {
		t.Errorf("logs -f = %q, %v; want %q", logs, err, want)
	}
	if _, err := f.app.ResourceLogs(ctx, "atl_alpha-db-1", false, -1); err == nil {
		t.Error("a negative tail: no error")
	}

	shell := []string{"sh", "-c", shellScript}
	for _, c := range []struct {
		ref  string
		root bool
		want []string
	}{
		{agent, false, sandbox.ExecArgv(resCAgent, f.app.Paths.TaskDir("alpha"), nil, shell)},
		{"atl_alpha-db-1", false, append([]string{"docker", "exec", "-it", resCDB}, shell...)},
		{"atl_alpha-db-1", true, append([]string{"docker", "exec", "-u", "0", "-it", resCDB}, shell...)},
	} {
		argv, err := f.app.ResourceShell(ctx, c.ref, c.root)
		if err != nil || !slices.Equal(argv, c.want) {
			t.Errorf("shell %s (root %v) = %q, %v; want %q", c.ref, c.root, argv, err, c.want)
		}
	}
	argv, err := f.app.ResourceShell(ctx, agent, true)
	if err != nil || !slices.Equal(argv[:4], []string{"docker", "exec", "-u", "0"}) || argv[len(argv)-1] != shellScript ||
		!slices.Contains(argv, f.app.Paths.TaskDir("alpha")) {
		t.Errorf("root shell in the task container = %q, %v", argv, err)
	}

	for _, ref := range []string{"atl_alpha_pgdata", "redis:7", "other", resCOther, "nope"} {
		if _, err := f.app.ResourceLogs(ctx, ref, false, 10); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("logs %s: %v; want not found", ref, err)
		}
		if _, err := f.app.ResourceShell(ctx, ref, false); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("shell %s: %v; want not found", ref, err)
		}
	}
	if _, err := f.app.ResourceShell(ctx, "atl_alpha-shop-1", false); err == nil || !strings.Contains(err.Error(), "not running") {
		t.Errorf("shell in a stopped container: %v", err)
	}

	for _, c := range f.d.allCalls() {
		if !slices.Contains(readOnlyDocker, resCmd(c)) {
			t.Errorf("docker %s: changes something", strings.Join(c, " "))
		}
	}

	n := f.d.ncalls()
	t.Setenv(sandbox.InEnv, "x-123456")
	if _, err := f.app.ResourceLogs(ctx, "atl_alpha-db-1", false, 10); err == nil || !strings.Contains(err.Error(), "inside a task container") {
		t.Errorf("logs inside a task container: %v", err)
	}
	if _, err := f.app.ResourceShell(ctx, "atl_alpha-db-1", false); err == nil || !strings.Contains(err.Error(), "inside a task container") {
		t.Errorf("shell inside a task container: %v", err)
	}
	if f.d.ncalls() != n {
		t.Error("refused inside a task container, but docker ran")
	}
}

// TestResourcesReadOnly: an inventory with its sizes, the seeding after it
// and a resolution run only docker commands that read.
func TestResourcesReadOnly(t *testing.T) {
	f := newResFixture(t)
	ctx := context.Background()
	_, _ = f.app.CollectResources(ctx, true)
	_ = f.app.SeedLedger(ctx)
	_, _ = f.app.ResolveResource(ctx, "atl_alpha-db-1", "")
	if len(f.d.allCalls()) == 0 {
		t.Fatal("no docker call")
	}
	for _, c := range f.d.allCalls() {
		if !slices.Contains(readOnlyDocker, resCmd(c)) {
			t.Errorf("docker %s: changes something", strings.Join(c, " "))
		}
	}
}
