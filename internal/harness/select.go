package harness

import (
	"errors"
	"fmt"
	"strings"
)

// ErrNone is Select's error when no harness is available.
var ErrNone = errors.New("no agent harness found (looked for: " + binaries() + ")")

// ErrNotAvailable is in Select's error when the harness chosen or
// preferred is not available.
var ErrNotAvailable = errors.New("not available")

// ChoiceError is Select's error when several harnesses are available and
// nothing chose one: the caller asks the user (a TUI picker, a numbered
// prompt on a TTY) and selects again with the answer as the explicit
// choice.
type ChoiceError struct {
	Available []Name
	// Workspace is set (by the caller) when a workspace is active, whose
	// atelier.toml can set the harness; else $ATL_HARNESS can.
	Workspace bool
}

func (e *ChoiceError) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "several agent harnesses are available (%s); choose one with --harness <name>, or %s:", joinNames(e.Available), e.Preference())
	for i, n := range e.Available {
		fmt.Fprintf(&b, "\n  %d. %s", i+1, n)
	}
	return b.String()
}

// Preference says how to set the harness new sessions use when none is
// chosen: in atelier.toml with a workspace (Workspace), else $ATL_HARNESS.
func (e *ChoiceError) Preference() string {
	if e.Workspace {
		return `set harness = "<name>" in atelier.toml`
	}
	return "set $" + EnvVar + "=<name>"
}

// Select picks the harness of a new session (docs/harness.md, "Selection"):
// the explicit choice if not "", else the preference preferred if not ""
// (preferredWhat names where it comes from in an error: atelier.toml's
// harness, or $ATL_HARNESS), else the only one available. A choice or
// preference must be available (no silent fallback: an error wrapping
// ErrNotAvailable). With none available it returns ErrNone, with several
// a *ChoiceError listing them (in available's order).
func Select(explicit, preferred, preferredWhat string, available []Name) (Harness, error) {
	pick := func(name, what string) (Harness, error) {
		h, err := Get(name)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", what, err)
		}
		for _, n := range available {
			if n == h.Name() {
				return h, nil
			}
		}
		found := "none"
		if len(available) > 0 {
			found = joinNames(available)
		}
		return nil, fmt.Errorf("%s: agent harness %s is %w: %s not found (available: %s)",
			what, h.Name(), ErrNotAvailable, h.Binary(), found)
	}
	if explicit != "" {
		return pick(explicit, "requested harness")
	}
	if preferred != "" {
		return pick(preferred, preferredWhat)
	}
	switch len(available) {
	case 0:
		return nil, ErrNone
	case 1:
		h, err := Get(string(available[0]))
		if err != nil {
			return nil, err
		}
		return h, nil
	}
	return nil, &ChoiceError{Available: append([]Name(nil), available...)}
}

// binaries is the binaries of every harness, comma-separated.
func binaries() string {
	b := make([]string, len(all))
	for i, h := range all {
		b[i] = h.Binary()
	}
	return strings.Join(b, ", ")
}
