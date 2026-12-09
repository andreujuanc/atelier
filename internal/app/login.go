package app

import (
	"errors"
	"os"
	"strings"
	"time"

	"github.com/andreujuanc/atelier/internal/harness"
)

// harnessLogin is how a harness logs in for sandboxed sessions, worked out
// in one place (App.harnessLogin) for every surface that says so: atl
// harness ls and a session start (HarnessLogin), the setup checklist
// (setupTokenItem, setupAgyAuthItem) and doctor (checkClaudeToken,
// checkAgyAuth). Each only words it its own way: they cannot disagree on
// whether it is logged in, or on how old a stored token is.
type harnessLogin struct {
	name harness.Name
	// env are its Harness.LoginEnv set where atl runs, in that order, as
	// "$NAME": they win over a stored login.
	env []string
	// stored: with none of env, the login `atl harness login` stored, in
	// path, at storedAt (zero when unknown).
	stored   bool
	path     string
	storedAt time.Time
	// age, expired and expiring are a stored Claude Code token's
	// (storedTokenAge): an expired one still counts as logged in, with a
	// warning everywhere.
	age               time.Duration
	expired, expiring bool
	// err is why the stored login cannot be read (with none of env): not
	// logged in.
	err error
}

// loggedIn reports whether l logs the harness in.
func (l harnessLogin) loggedIn() bool { return len(l.env) > 0 || l.stored }

// envList is l's env for a sentence: "$A, $B".
func (l harnessLogin) envList() string { return strings.Join(l.env, ", ") }

// storedOn is the local date the login was stored on, "" when unknown.
func (l harnessLogin) storedOn() string {
	if l.storedAt.IsZero() {
		return ""
	}
	return l.storedAt.Local().Format(time.DateOnly)
}

// harnessLogin is how harness n logs in for sandboxed sessions: its login
// variables where atl runs (Claude Code's from claudeAuth, what its
// sessions get), else what `atl harness login` stored. A login variable in
// atelier.toml does not count: atl never takes secrets from there.
func (a *App) harnessLogin(n harness.Name) harnessLogin {
	l := harnessLogin{name: n}
	if n == harness.Claude {
		auth, err := a.claudeAuth()
		switch {
		case errors.Is(err, errNoClaudeAuth):
		case err != nil:
			l.err = err
		case !auth.stored:
			for _, k := range claudeAuthVars {
				if _, ok := auth.vars[k]; ok {
					l.env = append(l.env, "$"+k)
				}
			}
		default:
			l.stored, l.path, l.storedAt = true, a.Paths.ClaudeToken(), auth.storedAt
			l.age, l.expired, l.expiring = a.storedTokenAge(auth.storedAt)
		}
		return l
	}
	for _, k := range harness.MustGet(n).LoginEnv() {
		if os.Getenv(k) != "" {
			l.env = append(l.env, "$"+k)
		}
	}
	if len(l.env) > 0 || n != harness.Antigravity {
		return l
	}
	if tok := a.agyAuthToken(); tok != "" {
		l.stored, l.path = true, tok
		if fi, err := os.Stat(tok); err == nil {
			l.storedAt = fi.ModTime()
		}
	}
	return l
}
