package sandbox

import (
	"reflect"
	"strings"
	"testing"
)

func TestParseActivity(t *testing.T) {
	// printed is argv's command line as the probe prints it: NULs (one
	// after each word) and newlines as spaces.
	printed := func(argv ...string) string {
		return strings.NewReplacer("\x00", " ", "\n", " ").Replace(strings.Join(argv, "\x00") + "\x00")
	}
	out := strings.Join([]string{
		"1\t0\t\t/sbin/docker-init -- sleep infinity",
		"7\t1\t\tsleep infinity",
		"8\t0\t3\tclaude",                                      // a session's Claude
		"9\t8\t3\tnode /x/mcp.js",                              // its helper: not counted
		"10\t9\t3\tbash -c helper",                             // what a helper started: not counted
		"11\t8\t3\t/bin/bash -c source snap.sh && eval 'make'", // a Bash tool command
		"12\t11\t3\tmake",                                      // ... shown by its child
		"13\t12\t3\tcc x.c",                                    // not listed apart
		"14\t8\t3\t-zsh",                                       // a login shell
		"20\t1\t3\tnode server.js",                             // left running by a command
		"30\t0\t\tbash",                                        // a docker exec shell
		"31\t0\t\tapt-get install -y jq",                       // as root: no environment
		"40\t0\t\t" + printed(ActivityArgs("c")[2:]...),        // this probe (another atl's)
		"41\t40\t\ttr \\0 \\n",                                 // ... and its children
		"50\t0\t\t" + printed(EndSessionCmd(3)...),             // atl's clean-ups
		"51\t0\t\t" + printed(KillSessionArgs("c", 12)[2:]...),
		"52\t51\t\tgrep -qx -- ATL_SESSION=12",                     // ... and their children
		"53\t0\t\tsh -c foo atl-kill-session kill 3",               // not atl's clean-up
		"54\t0\t\t" + printed(EndSessionCmd(3)...) + "x",           // nor this
		"55\t8\t3\t/bin/bash -c eval 'grep -rn atl-end-session .'", // a Bash tool command naming it
		"56\t1\t\tpython3 -m http.server --name atl-activity",      // an orphan naming the probe
		"57\t1\t\tnode watch.js " + InBin + " statusline",          // ... or atl's status line
		"58\t1\t\t" + InBin + " hook Stop",                         // atl's hook, exec'd by its shell
		"59\t1\t\t" + printed(InBin, "relay"),                      // the main command of the tcp transport
		"66\t1\t\t" + printed(InBin, "relay", "-x"),                // not it
		"60\t0\t4\tclaude",                                         // another session
		"61\t60\t4\tsh -c sleep 100",
		"62\t60\t4\t/bin/sh -c '" + InBin + "' hook PostToolUse", // atl's hook, as gen.HookCommand writes it
		"63\t60\t4\t/bin/sh -c " + InBin + " statusline",
		"64\t60\t4\t/bin/sh -c '" + InBin + "' hook --harness antigravity PreToolUse",
		"65\t60\t4\t/bin/sh -c '" + InBin + "' hook PostToolUse; make", // not only atl's hook
		"garbage",
		"",
	}, "\n")
	want := []Proc{
		{PID: 11, Session: 3, Command: "make"},
		{PID: 14, Session: 3, Command: "-zsh"},
		{PID: 20, Session: 3, Command: "node server.js"},
		{PID: 30, Command: "bash"},
		{PID: 31, Command: "apt-get install -y jq"},
		{PID: 53, Command: "sh -c foo atl-kill-session kill 3"},
		{PID: 54, Command: strings.TrimSpace(printed(EndSessionCmd(3)...)) + " x"},
		{PID: 55, Session: 3, Command: "/bin/bash -c eval 'grep -rn atl-end-session .'"},
		{PID: 56, Command: "python3 -m http.server --name atl-activity"},
		{PID: 57, Command: "node watch.js " + InBin + " statusline"},
		{PID: 61, Session: 4, Command: "sh -c sleep 100"},
		{PID: 65, Session: 4, Command: "/bin/sh -c '" + InBin + "' hook PostToolUse; make"},
		{PID: 66, Command: InBin + " relay -x"},
	}
	got, roots := ParseActivity(out)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got  %+v\nwant %+v", got, want)
	}
	if !reflect.DeepEqual(roots, map[int64]bool{3: true, 4: true}) {
		t.Fatalf("roots %v", roots)
	}
	if got, roots := ParseActivity(strings.Join(strings.Split(out, "\n")[:4], "\n")); len(got) != 0 || !roots[3] {
		t.Fatalf("idle task: %+v %v", got, roots)
	}
}
