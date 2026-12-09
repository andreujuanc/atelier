package hook

import (
	"errors"
	"os"
	"strings"

	"github.com/andreujuanc/atelier/internal/workspace"
)

// workspaceArg takes every --workspace (-w) flag off args, the arguments of
// `atl hook` or `atl statusline`, in any of pflag's spellings (-w V, -wV,
// -w=V, --workspace V, --workspace=V) up to a "--", which is kept with
// all that follows; the last one given wins. Both the fast path
// (`atl hook -w ws <event>`, cmd/atl) and cobra (`atl -w ws hook <event>`:
// the hook commands parse their own flags, so cobra passes them the
// root's as well) hand them over, and hook.Main would take -w for the
// event. rest is args without them, also on an error: a -w with no value
// after it.
func workspaceArg(args []string) (ws string, rest []string, err error) {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--":
			return ws, append(rest, args[i:]...), nil
		case arg == "-w" || arg == "--workspace":
			if i+1 == len(args) {
				return ws, rest, errors.New(arg + " needs a value (usage: atl hook [-w <workspace>] [--harness <name>] <event>)")
			}
			i++
			ws = args[i]
		case strings.HasPrefix(arg, "--workspace="):
			ws = strings.TrimPrefix(arg, "--workspace=")
		case strings.HasPrefix(arg, "-w"): // -wV, -w=V
			ws = strings.TrimPrefix(strings.TrimPrefix(arg, "-w"), "=")
		default:
			rest = append(rest, arg)
		}
	}
	return ws, rest, nil
}

// setWorkspace sets $ATL_WORKSPACE to ws, a -w value, for the run (the
// hooks and the status line read only the environment: see
// workspace.HookPaths), unless ws is empty; undo restores the variable.
func setWorkspace(ws string) (undo func()) {
	if ws == "" {
		return func() {}
	}
	old, had := os.LookupEnv(workspace.Var)
	os.Setenv(workspace.Var, ws)
	return func() {
		if had {
			os.Setenv(workspace.Var, old)
		} else {
			os.Unsetenv(workspace.Var)
		}
	}
}
