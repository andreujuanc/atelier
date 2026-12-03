package hook

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// AgyWrapperEnv is the variable the window's wrapper of agy (app's
// agyEndScript) exports to agy, and so to its hooks: the wrapper's pid.
// The agy the window runs is the wrapper's child.
const AgyWrapperEnv = "ATL_AGY_WRAPPER_PID"

// procRoot and getppid are where agyNested reads processes (tests change
// them).
var (
	procRoot = "/proc"
	getppid  = os.Getppid
)

// maxAncestors bounds agyNested's walk up the process tree.
const maxAncestors = 64

// agyNested reports whether this Antigravity hook runs for an agy other
// than the one the session's window runs: one started by a tool of that
// agy (run_command, in the foreground or in the background), which
// inherits the window's variables (ATL_SESSION, ATL_LAUNCH) but must not
// move the window's session row. Hooks of the window's agy itself, its
// subagents' included, run in its children (agy 1.5 runs each hook as
// `sh -c <command>`: the hook is its child or grandchild).
//
// The window's agy is the child of the wrapper ($ATL_AGY_WRAPPER_PID). The
// hook is nested when no ancestor of it is that child (the hook does not
// run under the window's wrapper at all), or when a process between the
// hook and that child is itself an agy: the same executable as that child,
// or one named agy or antigravity. A shell agy runs the hook with is
// neither.
//
// It fails open: false (the window's agy) without the variable (a session
// launched before atl exported it) or when /proc cannot be read. Only a
// session's state rides on it, never the ro guard; and through a gate, it
// is the task's own claim about its own rows (sandbox.ControlRequest.Nested).
func agyNested(env func(string) string) bool {
	wrapper, err := strconv.Atoi(env(AgyWrapperEnv))
	if err != nil || wrapper <= 1 {
		return false
	}
	pid := getppid()
	if pid == wrapper {
		return false // the wrapper itself (atl's SessionEnd)
	}
	var between []int
	for i := 0; ; i++ {
		if pid <= 1 || i >= maxAncestors {
			return true // not under the window's wrapper
		}
		ppid, _, err := procStat(pid)
		if err != nil {
			return false // no telling
		}
		if ppid == wrapper {
			break
		}
		between = append(between, pid)
		pid = ppid
	}
	exe := procExe(pid)
	_, comm, _ := procStat(pid)
	for _, b := range between {
		_, c, _ := procStat(b)
		if e := procExe(b); e != "" && e == exe {
			return true
		}
		if c == "agy" || c == "antigravity" || (comm != "" && c == comm) {
			return true
		}
	}
	return false
}

// procStat returns the parent pid and the command name (comm) of process
// pid, from /proc/<pid>/stat: "<pid> (<comm>) <state> <ppid> ...", where
// comm may hold spaces and parentheses (it ends at the last ")").
func procStat(pid int) (ppid int, comm string, err error) {
	b, err := os.ReadFile(filepath.Join(procRoot, strconv.Itoa(pid), "stat"))
	if err != nil {
		return 0, "", err
	}
	open, end := bytes.IndexByte(b, '('), bytes.LastIndexByte(b, ')')
	if open < 0 || end < open {
		return 0, "", errors.New("unreadable stat")
	}
	f := strings.Fields(string(b[end+1:]))
	if len(f) < 2 {
		return 0, "", errors.New("unreadable stat")
	}
	ppid, err = strconv.Atoi(f[1])
	if err != nil {
		return 0, "", err
	}
	return ppid, string(b[open+1 : end]), nil
}

// procExe returns the executable of process pid ("" if it cannot be read).
func procExe(pid int) string {
	exe, err := os.Readlink(filepath.Join(procRoot, strconv.Itoa(pid), "exe"))
	if err != nil {
		return ""
	}
	return strings.TrimSuffix(exe, " (deleted)")
}
