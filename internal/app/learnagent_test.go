package app

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/andreujuanc/atelier/internal/config"
	"github.com/andreujuanc/atelier/internal/harness"
	"github.com/andreujuanc/atelier/internal/learn"
	"github.com/andreujuanc/atelier/internal/sandbox"
)

// TestLearnAgent: atl learn's analysis agent is chosen as atl token's:
// --agent, else the workspace's default agent, else the one installed;
// several or none is an error saying how to choose, and what for.
func TestLearnAgent(t *testing.T) {
	ctx := context.Background()
	t.Setenv(harness.EnvVar, "")
	os.Unsetenv(harness.EnvVar)
	a := &App{Paths: config.Paths{StateDir: t.TempDir()}, Sandbox: &sandbox.Config{Image: "atelier-task"}}
	var st ImageStatus
	old := imageStatus
	t.Cleanup(func() { imageStatus = old })
	imageStatus = func(*App, context.Context) (ImageStatus, error) { return st, nil }

	if got, err := a.LearnAgent(ctx, "agy"); err != nil || got != harness.Antigravity {
		t.Errorf("--agent agy: %v %v", got, err)
	}
	t.Setenv(harness.EnvVar, "antigravity")
	if got, err := a.LearnAgent(ctx, ""); err != nil || got != harness.Antigravity {
		t.Errorf("default agent: %v %v", got, err)
	}
	if got, err := a.LearnAgent(ctx, "claude"); err != nil || got != harness.Claude {
		t.Errorf("--agent over the default: %v %v", got, err)
	}
	t.Setenv(harness.EnvVar, "")
	os.Unsetenv(harness.EnvVar)
	st = ImageStatus{Tag: "atelier-task", Present: true, Harnesses: []harness.Name{harness.Antigravity}}
	if got, err := a.LearnAgent(ctx, ""); err != nil || got != harness.Antigravity {
		t.Errorf("agy-only image: %v %v", got, err)
	}
	st.Harnesses = []harness.Name{harness.Claude, harness.Antigravity}
	if _, err := a.LearnAgent(ctx, ""); err == nil || !strings.Contains(err.Error(), "the task image atelier-task has Claude Code, Antigravity") ||
		!strings.Contains(err.Error(), "or pass --agent claude|antigravity") {
		t.Errorf("both: %v", err)
	}
	st = ImageStatus{Tag: "atelier-task"}
	if _, err := a.LearnAgent(ctx, ""); err == nil || !strings.Contains(err.Error(), "cannot tell which agent to run atl learn with") {
		t.Errorf("not built: %v", err)
	}
}

// agyLearnStub puts a stub agy in newEnv's bin: it records its argv and
// stdin and answers, in agy's JSON result, the pre-clean's answer
// (precleanAnswer's occurrences) or <out>/agy-analyse for Analyse;
// <out>/agy-mode "fail" answers agy's failed result (exit 1).
func agyLearnStub(t *testing.T, e *env) {
	t.Helper()
	var claudeRes struct {
		Structured json.RawMessage `json:"structured_output"`
	}
	if err := json.Unmarshal([]byte(precleanAnswer), &claudeRes); err != nil {
		t.Fatal(err)
	}
	pre, _ := json.Marshal(string(claudeRes.Structured))
	stub := fmt.Sprintf(`#!/bin/sh
out=%q
printf '%%s\0' "$@" > "$out/agy-argv"

cat > "$out/agy-stdin.$$"
echo call >> "$out/agy-calls"
if [ "$(cat "$out/agy-mode" 2> /dev/null)" = fail ]; then
	echo '{"conversation_id":"","status":"ERROR","response":"","error":"authentication failed or timed out","finished_reason":"error"}'
	exit 1
fi
case "$*" in
*new_learnings*) cp "$out/agy-stdin.$$" "$out/agy-analyse-stdin"; printf '{"status":"SUCCESS","response":%%s}\n' "$(cat "$out/agy-analyse")" ;;
*) cp "$out/agy-stdin.$$" "$out/agy-preclean-stdin"; echo '{"conversation_id":"c1","status":"SUCCESS","response":'%s',"num_turns":1}' ;;
esac
`, e.out, string(pre))
	if err := os.WriteFile(filepath.Join(filepath.Dir(e.out), "bin", "agy"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	ans, _ := json.Marshal(`{"assignments":[{"index":0,"new":"np"}],"new_learnings":[{"label":"np","text":"Write no prose"}]}`)
	e.setStub(t, "agy-analyse", string(ans))
}

// TestLearnAgyHost: with the sandbox off and both agents on PATH, atl
// learn needs a choice; with Antigravity (--agent, or the default agent)
// both passes run the host's agy, the prompt on stdin, and their result
// is read; the pre-clean cache is by agent.
func TestLearnAgyHost(t *testing.T) {
	e := newEnv(t)
	learnStub(t, e)
	agyLearnStub(t, e)
	ctx := context.Background()
	e.learnTask(t, "a", "write no prose\n")

	if _, err := e.app.Learn(ctx, "", "", false); err == nil || !strings.Contains(err.Error(), "PATH has Claude Code, Antigravity") ||
		!strings.Contains(err.Error(), "--agent claude|antigravity") {
		t.Fatalf("both on PATH: %v", err)
	}
	if e.stubCount(t, "calls")+e.stubCount(t, "agy-calls") != 0 {
		t.Fatal("a call without an agent")
	}

	run, err := e.app.Learn(ctx, "", "antigravity", false)
	if err != nil || run.Tasks[0].Status != PrecleanRan || len(run.Tasks[0].Occurrences) != 1 || run.Analyse.Assigned != 1 || run.Analyse.Err != nil {
		t.Fatalf("%v %+v %+v", err, run.Tasks, run.Analyse)
	}
	if n, m := e.stubCount(t, "agy-calls"), e.stubCount(t, "calls"); n != 2 || m != 0 {
		t.Errorf("%d agy calls, %d claude calls", n, m)
	}
	argv := strings.Split(strings.TrimSuffix(readFile(t, filepath.Join(e.out, "agy-argv")), "\x00"), "\x00")
	l := learn.Defaults().Learner(harness.Antigravity)
	if want := l.AnalyseCall().Argv[1:]; !slices.Equal(argv, want) {
		t.Errorf("agy argv:\n%q\nwant\n%q", argv, want)
	}
	if in := readFile(t, filepath.Join(e.out, "agy-preclean-stdin")); !strings.Contains(in, "You read the record of one software task") ||
		!strings.Contains(in, `"write no prose`) {
		t.Errorf("pre-clean stdin:\n%s", in)
	}
	if in := readFile(t, filepath.Join(e.out, "agy-analyse-stdin")); !strings.Contains(in, "You group a human's statements") {
		t.Errorf("analyse stdin:\n%s", in)
	}
	if out := e.app.Out.(interface{ String() string }).String(); !strings.Contains(out, "with agy's default model (effort low)") {
		t.Errorf("progress: %s", out)
	}

	// The default agent chooses it too; the pre-clean is cached for it.
	t.Setenv(harness.EnvVar, "agy")
	if run, err := e.app.Learn(ctx, "", "", false); err != nil || run.Tasks[0].Status != PrecleanCached || e.stubCount(t, "agy-calls") != 2 {
		t.Errorf("default agent: %v %+v", err, run.Tasks)
	}
	if ds, err := learnDigests(ctx, e.app, "", ""); err != nil || len(ds) != 1 {
		t.Errorf("digests: %v %v", ds, err)
	}
	// Claude Code's is another cache: pre-clean runs again, with claude.
	if run, err := e.app.Learn(ctx, "", "claude", false); err != nil || run.Tasks[0].Status != PrecleanRan || e.stubCount(t, "calls") != 1 {
		t.Errorf("claude: %v %+v", err, run.Tasks)
	}

	// agy's failed result is the error, with what agy said.
	e.setStub(t, "agy-mode", "fail")
	e.learnTask(t, "b", "write no prose either\n")
	pts, err := precleanRun(ctx, e.app, "b", "antigravity")
	if err != nil || pts[0].Status != PrecleanFailed || !strings.Contains(pts[0].Err.Error(), "agy: authentication failed or timed out") {
		t.Errorf("failed: %v %+v", err, pts)
	}
}

// TestLearnAgySandbox: with the sandbox on, Antigravity's calls run in the
// learner's container with its own ~/.gemini (agy's settings, onboarding
// and the stored login's project files; the token mounted read-only), no
// Claude dir or token; without a stored login (or agy key) the error says
// to log Antigravity in, and an image without agy says so.
func TestLearnAgySandbox(t *testing.T) {
	e, fd := sandboxEnv(t)
	learnStub(t, e)
	agyLearnStub(t, e)
	learnerDockerStub(t, e)
	ctx := context.Background()
	p := e.app.Paths
	e.learnTask(t, "a", "write no prose\n")
	t.Setenv(harness.EnvVar, "antigravity")
	fd.imageAgy = true

	_, err := e.app.Learn(ctx, "", "", false)
	if err == nil || !strings.Contains(err.Error(), "run `atl harness login antigravity`") || strings.Contains(err.Error(), "Claude Code token") {
		t.Fatalf("no login: %v", err)
	}
	if len(fd.find("run")) != 0 {
		t.Errorf("a container without a login: %q", fd.find("run"))
	}

	home := t.TempDir()
	writeAgyLogin(t, filepath.Join(home, ".gemini"))
	if err := e.app.storeAgyLogin(home); err != nil {
		t.Fatal(err)
	}
	// What an earlier run left in the learner's dir goes.
	stale := filepath.Join(p.LearnerAgyDir(), "antigravity-cli", "mcp_config.json")
	if err := os.MkdirAll(filepath.Dir(stale), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stale, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	run, err := e.app.Learn(ctx, "", "", false)
	if err != nil || run.Tasks[0].Status != PrecleanRan || run.Analyse.Assigned != 1 || run.Analyse.Err != nil {
		t.Fatalf("%v %+v %+v", err, run.Tasks, run.Analyse)
	}
	runs := fd.find("run")
	if len(runs) != 1 {
		t.Fatalf("docker run calls: %q", runs)
	}
	dr := strings.Join(runs[0], " ")
	userHome, _ := os.UserHomeDir()
	gemini := filepath.Join(userHome, ".gemini")
	for _, want := range []string{
		"--mount type=bind,src=" + p.LearnerAgyDir() + ",dst=" + gemini + " ",
		"--mount type=bind,src=" + p.AgyAuthToken() + ",dst=" + filepath.Join(gemini, "antigravity-cli", "antigravity-oauth-token") + ",readonly ",
		"--env AGY_CLI_FORCE_FILE_TOKEN_STORAGE=true ",
		"--workdir /tmp/atl-learner ",
		"--pull=never ",
	} {
		if !strings.Contains(dr, want) {
			t.Errorf("docker run lacks %q:\n%s", want, dr)
		}
	}
	for _, never := range []string{"CLAUDE_CONFIG_DIR", p.LearnerClaudeDir(), testToken, p.AgyAuthDir() + " ", "/run/atl"} {
		if strings.Contains(dr, never) {
			t.Errorf("docker run has %q:\n%s", never, dr)
		}
	}
	if n := strings.Count(dr, "--mount "); n != 2 {
		t.Errorf("%d mounts:\n%s", n, dr)
	}
	execArgs := strings.Split(strings.TrimSuffix(readFile(t, filepath.Join(e.out, "docker-exec")), "\x00"), "\x00")
	want := append([]string{"exec", "-i", fakeContainerID, "sh", "-c", learnerTimeoutScript, "290"},
		learn.Defaults().Learner(harness.Antigravity).AnalyseCall().Argv...)
	if !slices.Equal(execArgs, want) {
		t.Errorf("docker exec:\n%q\nwant\n%q", execArgs, want)
	}
	agy := p.LearnerAgyDir()
	if s := readFile(t, filepath.Join(agy, filepath.FromSlash(agySettingsRel))); !strings.Contains(s, learnerWorkdir) {
		t.Errorf("settings: %s", s)
	}
	for _, rel := range []string{agyOnboardRel, agyProjectIDRel, agyProjectRel, agyTokenRel} {
		if _, err := os.Lstat(filepath.Join(agy, filepath.FromSlash(rel))); err != nil {
			t.Errorf("%s: %v", rel, err)
		}
	}
	if tok := readFile(t, filepath.Join(agy, filepath.FromSlash(agyTokenRel))); tok != "" {
		t.Error("the token was copied, not mounted")
	}
	if _, err := os.Lstat(stale); !os.IsNotExist(err) {
		t.Errorf("stale file: %v", err)
	}

	// An image without agy: said, and the container goes.
	fd.imageAgy = false
	e.app.agyImages.Clear()
	if err := os.Remove(filepath.Join(p.StateDir, agyImagesFile)); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	e.learnTask(t, "b", "write no prose either\n")
	if _, err := e.app.Learn(ctx, "b", "", false); err == nil || !strings.Contains(err.Error(), "has no agy") {
		t.Errorf("no agy: %v", err)
	}
	ch := fd.changes()
	if last := ch[len(ch)-1]; strings.Join(last, " ") != "rm -f "+fakeContainerID {
		t.Errorf("last docker call: %q", last)
	}
}
