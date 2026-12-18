package tmux

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestCopy: Copy puts the text in a paste buffer and sends it to the
// terminal attached to the session as OSC 52. The terminal is a pane of a
// second tmux server ("outer", set-clipboard on, as a terminal that takes
// OSC 52), which turns the sequence it receives into a buffer of its own.
// The text also goes to the host's clipboard tool (pbcopy on macOS), here
// a fake one, run with LANG naming UTF-8 whatever atl's says.
func TestCopy(t *testing.T) {
	t.Setenv("LANG", "C")
	clip := fakeClipboard(t, "")
	c := testClient(t)
	ctx := context.Background()
	text := "echo 'héllo' \\\n  --a-long-flag=\"x y\"\n\ttabbed\n"

	// No session, a session without a terminal, nothing to copy.
	if err := c.Copy(ctx, "atl-t", []byte(text)); !errors.Is(err, ErrNoClient) {
		t.Errorf("Copy without the session: %v, want ErrNoClient", err)
	}
	if _, err := c.NewWindow(ctx, WindowSpec{Session: "atl-t", Name: "claude", Argv: []string{"sleep", "300"}}); err != nil {
		t.Fatal(err)
	}
	if err := c.Copy(ctx, "atl-t", []byte(text)); !errors.Is(err, ErrNoClient) {
		t.Errorf("Copy without a terminal: %v, want ErrNoClient", err)
	}
	if err := c.Copy(ctx, "atl-t", nil); err == nil {
		t.Error("Copy of nothing succeeded")
	}
	if out, _ := c.run(ctx, "list-buffers", "-F", "#{buffer_name}"); out != "" {
		t.Fatalf("buffers after refused copies: %q", out)
	}
	if _, err := os.Stat(clip.out); !os.IsNotExist(err) {
		t.Fatalf("the clipboard tool ran for refused copies (%v)", err)
	}

	// The tmux server under test takes any terminal for one that does OSC
	// 52 (the outer server's panes have its default-terminal).
	if _, err := c.run(ctx, "set-option", "-as", "terminal-features", ",*:clipboard"); err != nil {
		t.Fatal(err)
	}
	outer := testClient(t)
	if _, err := outer.run(ctx, "set-option", "-g", "set-clipboard", "on"); err != nil {
		t.Fatal(err)
	}
	attach := []string{"env", "-u", "TMUX", "tmux", "-L", c.Socket, "attach-session", "-t", "=atl-t"}
	if _, err := outer.NewWindow(ctx, WindowSpec{Session: "terminal", Argv: attach}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		out, err := c.run(ctx, "list-clients", "-t", "=atl-t", "-F", "#{client_name}")
		if err == nil && out != "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no terminal attached to atl-t: %q, %v", out, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	// Another session's terminal does not matter (there is none here, and
	// a session named like a prefix is not the session).
	if err := c.Copy(ctx, "atl", []byte(text)); !errors.Is(err, ErrNoClient) {
		t.Errorf("Copy to a session name prefix: %v, want ErrNoClient", err)
	}

	if err := c.Copy(ctx, "atl-t", []byte(text)); err != nil {
		t.Fatal(err)
	}
	if out, err := c.runRaw(ctx, "show-buffer"); err != nil || out != text {
		t.Errorf("paste buffer = %q, %v; want %q", out, err, text)
	}
	deadline = time.Now().Add(10 * time.Second)
	for {
		out, err := outer.runRaw(ctx, "show-buffer")
		if err == nil && out == text {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the terminal's clipboard (outer buffer) = %q, %v; want %q", out, err, text)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if b, err := os.ReadFile(clip.out); err != nil || string(b) != text {
		t.Errorf("the clipboard tool got %q, %v; want %q", b, err, text)
	}
	if b, err := os.ReadFile(clip.env); err != nil || !strings.Contains("\n"+string(b), "\nLANG=en_US.UTF-8\n") ||
		strings.Count("\n"+string(b), "\nLANG=") != 1 {
		t.Errorf("the clipboard tool's environment: %q, %v", b, err)
	}

	// The clipboard tool fails: its error is Copy's, and the terminal
	// still has the copy.
	fakeClipboard(t, "echo 'no pasteboard' >&2; exit 3")
	if err := c.Copy(ctx, "atl-t", []byte("second")); err == nil ||
		!strings.Contains(err.Error(), "no pasteboard") || strings.Contains(err.Error(), "second") {
		t.Errorf("Copy with a failing clipboard tool: %v", err)
	}
	if out, err := c.runRaw(ctx, "show-buffer"); err != nil || out != "second" {
		t.Errorf("paste buffer = %q, %v; want %q", out, err, "second")
	}
}

// TestCopyToHostTimeout: a clipboard tool that hangs is given up on.
func TestCopyToHostTimeout(t *testing.T) {
	clip := fakeClipboard(t, "exec sleep 60")
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	if err := copyToHost(ctx, clip.tool, []byte("x")); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("copyToHost: %v, want the deadline", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("copyToHost took %v", d)
	}
}

// clipboard is a fake host clipboard tool (fakeClipboard): it writes its
// standard input to out and its environment to env.
type clipboard struct{ tool, out, env string }

// fakeClipboard makes hostClipboard, for the test, a script that saves
// what it gets (see clipboard) and then runs the shell code then ("" for
// nothing).
func fakeClipboard(t *testing.T, then string) clipboard {
	t.Helper()
	dir := t.TempDir()
	c := clipboard{tool: filepath.Join(dir, "pbcopy"), out: filepath.Join(dir, "out"), env: filepath.Join(dir, "env")}
	script := "#!/bin/sh\nenv > '" + c.env + ".tmp'; mv '" + c.env + ".tmp' '" + c.env + "'\n" +
		"cat > '" + c.out + ".tmp' && mv '" + c.out + ".tmp' '" + c.out + "'\n" + then + "\n"
	if err := os.WriteFile(c.tool, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	old := hostClipboard
	hostClipboard = c.tool
	t.Cleanup(func() { hostClipboard = old })
	return c
}

// runRaw is run without trimming the output.
func (c *Client) runRaw(ctx context.Context, args ...string) (string, error) {
	var out strings.Builder
	cmd := exec.CommandContext(ctx, "tmux", c.args(args...)...)
	cmd.Stdout = &out
	cmd.Stderr = os.Stderr
	err := cmd.Run()
	return out.String(), err
}
