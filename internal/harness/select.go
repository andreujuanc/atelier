package harness

import (
	"errors"
	"fmt"
	"slices"
	"strings"
)

// ErrNone is Select's error when no harness is installed.
var ErrNone = errors.New("no agent harness found (looked for: " + binaries() + ")")

// ErrNotAvailable is in Select's error when the harness chosen or
// preferred is not installed.
var ErrNotAvailable = errors.New("not available")

// ErrNotLoggedIn is in Select's error when the harness chosen or
// preferred is installed but not logged in (Options.NotLoggedIn), and
// when harnesses are installed but none is logged in.
var ErrNotLoggedIn = errors.New("not logged in")

// The reasons a harness is not ready, as ChoiceError.Unready gives them:
// the words of the status every surface shows (docs/harness.md).
const (
	WhyNotInstalled = "not installed"
	WhyNotLoggedIn  = "not logged in"
)

// Unready is a harness a new session cannot run, and why (WhyNotInstalled,
// WhyNotLoggedIn).
type Unready struct {
	Name Name
	Why  string
}

// ChoiceError is Select's error when the user is to choose the harness of
// a new session among several ready ones: always when the caller can ask
// (Options.Ask), the default then preselected; else only when there is no
// default. When the caller can ask and the default is not ready, also
// among a single ready one (Unavailable): the user then sees why the
// default is not offered instead of an error. The caller asks (a TUI
// picker, a numbered prompt on a TTY) and selects again with the answer
// as the explicit choice.
type ChoiceError struct {
	// Available are the ready harnesses, in All's order.
	Available []Name
	// Default is the one to preselect (Options.Preferred, ready); ""
	// none.
	Default Name
	// Unready are the other harnesses, in All's order: shown, not
	// selectable.
	Unready []Unready
	// Unavailable is the default when it is not ready (it is then among
	// Unready, and Default is ""): the caller says so; "" none.
	Unavailable Name
	// Workspace is set (by the caller) when a workspace is active, whose
	// default `atl harness default` sets; else $ATL_HARNESS does. Atl is
	// how that command starts for it ("atl -w <name>"; "" means "atl").
	Workspace bool
	Atl       string
}

func (e *ChoiceError) Error() string {
	var b strings.Builder
	if e.Unavailable != "" {
		fmt.Fprintf(&b, "the default agent harness %s is not ready; choose one with --harness <name>, or %s:", e.Unavailable, e.Preference())
	} else {
		fmt.Fprintf(&b, "several agent harnesses are ready (%s); choose one with --harness <name>, or %s:", joinNames(e.Available), e.Preference())
	}
	for i, n := range e.Available {
		fmt.Fprintf(&b, "\n  %d. %s", i+1, n)
	}
	return b.String()
}

// Preference says how to set the default harness, which a new session
// runs when there is nobody to ask: `atl harness default` with a
// workspace (Workspace), else $ATL_HARNESS.
func (e *ChoiceError) Preference() string {
	if e.Workspace {
		atl := e.Atl
		if atl == "" {
			atl = "atl"
		}
		return "set a default with `" + atl + " harness default <name>`"
	}
	return "set $" + EnvVar + "=<name>"
}

// Options is what Select picks the harness of a new session from.
type Options struct {
	// Explicit is the user's choice (--harness, a picker's answer); ""
	// none.
	Explicit string
	// Preferred is the default ($ATL_HARNESS from the environment, else
	// atelier.toml's harness); PreferredWhat names where it comes from in
	// an error.
	Preferred, PreferredWhat string
	// Installed are the harnesses found where the session runs.
	Installed []Name
	// NotLoggedIn are those of Installed that are not logged in, with why
	// and how to log in. A harness is ready when installed and logged in.
	NotLoggedIn map[Name]error
	// Ask: the caller can ask the user (a TUI, a CLI on a terminal), so
	// several ready harnesses are a *ChoiceError even with a default,
	// which it preselects: the default never hides the others.
	Ask bool
}

// Select picks the harness of a new session (docs/harness.md,
// "Selection") among the ready ones (installed and logged in): the
// explicit choice if not ""; else, when the caller can ask (Ask) and
// several are ready, none (a *ChoiceError, the preference preselected);
// else the preference if not ""; else the only one ready. A choice or
// preference must be ready (no silent fallback): an error wrapping
// ErrNotAvailable (not installed) or ErrNotLoggedIn (with why); except
// that with Ask a preference merely not ready (a known name) is a
// *ChoiceError (Unavailable, nothing preselected) when any is ready. With
// none installed it returns ErrNone; with some but none logged in, an
// error wrapping ErrNotLoggedIn; with several ready and no preference (or
// Ask), a *ChoiceError.
func Select(o Options) (Harness, error) {
	var ready []Name
	var unready []Unready
	for _, h := range all {
		n := h.Name()
		switch {
		case !slices.Contains(o.Installed, n):
			unready = append(unready, Unready{n, WhyNotInstalled})
		case o.NotLoggedIn[n] != nil:
			unready = append(unready, Unready{n, WhyNotLoggedIn})
		default:
			ready = append(ready, n)
		}
	}
	installed := func() string {
		if len(o.Installed) == 0 {
			return "none"
		}
		return joinNames(o.Installed)
	}
	pick := func(name, what string) (Harness, error) {
		h, err := Get(name)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", what, err)
		}
		if !slices.Contains(o.Installed, h.Name()) {
			return nil, fmt.Errorf("%s: agent harness %s is %w: %s not found (available: %s)",
				what, h.Name(), ErrNotAvailable, h.Binary(), installed())
		}
		if why := o.NotLoggedIn[h.Name()]; why != nil {
			return nil, fmt.Errorf("%s: agent harness %s is %w: %w", what, h.Name(), ErrNotLoggedIn, why)
		}
		return h, nil
	}
	if o.Explicit != "" {
		return pick(o.Explicit, "requested harness")
	}
	var def Name
	if o.Preferred != "" {
		h, err := pick(o.Preferred, o.PreferredWhat)
		switch {
		case err == nil && o.Ask && len(ready) >= 2:
			def = h.Name()
		case err != nil && o.Ask && len(ready) > 0 && (errors.Is(err, ErrNotAvailable) || errors.Is(err, ErrNotLoggedIn)):
			// A default merely not ready does not block whoever can be
			// asked: the picker shows it among Unready, with why, and
			// offers the ready ones, even a single one.
			g, _ := Get(o.Preferred) // known: pick got past Get
			return nil, &ChoiceError{Available: ready, Unready: unready, Unavailable: g.Name()}
		default:
			return h, err
		}
	}
	switch len(ready) {
	case 0:
		if len(o.Installed) == 0 {
			return nil, ErrNone
		}
		var whys []string
		for _, h := range all {
			if why := o.NotLoggedIn[h.Name()]; why != nil {
				whys = append(whys, string(h.Name())+": "+why.Error())
			}
		}
		return nil, fmt.Errorf("no agent harness is ready (installed, but %w): %s", ErrNotLoggedIn, strings.Join(whys, "; "))
	case 1:
		return Get(string(ready[0]))
	}
	return nil, &ChoiceError{Available: ready, Default: def, Unready: unready}
}

// binaries is the binaries of every harness, comma-separated.
func binaries() string {
	b := make([]string, len(all))
	for i, h := range all {
		b[i] = h.Binary()
	}
	return strings.Join(b, ", ")
}
