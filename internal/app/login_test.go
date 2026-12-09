package app

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/andreujuanc/atelier/internal/config"
	"github.com/andreujuanc/atelier/internal/harness"
	"github.com/andreujuanc/atelier/internal/sandbox"
)

// TestHarnessLoginSurfaces: one harnessLogin says how each harness logs in
// for sandboxed sessions, and every surface agrees with it: atl harness ls
// and the session start (HarnessLogin, harnessLoginErr), the setup
// checklist and doctor. They word it their own way, but none says logged
// in while another says not, and they name the same variables.
func TestHarnessLoginSurfaces(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	const (
		writeNone = iota
		writeToken
		writeGarbage
		writeAgy
	)
	for _, c := range []struct {
		name   string
		h      harness.Name
		env    map[string]string
		write  int
		age    time.Duration // of a stored Claude Code token
		vars   []string      // harnessLogin's env
		stored bool
		ok     bool       // logged in (HarnessLogin, harnessLoginErr)
		login  string     // HarnessLogin's text has it
		setup  SetupState // the setup item, the harness preferred
		level  string     // doctor's check
		text   string     // both the setup item and doctor say it
	}{
		{name: "claude env", h: harness.Claude, env: map[string]string{"CLAUDE_CODE_OAUTH_TOKEN": testToken},
			vars: []string{"$CLAUDE_CODE_OAUTH_TOKEN"}, ok: true, login: "$CLAUDE_CODE_OAUTH_TOKEN", setup: SetupOK, level: "ok",
			text: "from the environment: $CLAUDE_CODE_OAUTH_TOKEN"},
		{name: "claude both vars", h: harness.Claude, env: map[string]string{"CLAUDE_CODE_OAUTH_TOKEN": testToken, "ANTHROPIC_API_KEY": "sk-ant-api"},
			write: writeToken, vars: []string{"$CLAUDE_CODE_OAUTH_TOKEN", "$ANTHROPIC_API_KEY"}, ok: true, login: "$CLAUDE_CODE_OAUTH_TOKEN",
			setup: SetupOK, level: "ok", text: "from the environment: $CLAUDE_CODE_OAUTH_TOKEN, $ANTHROPIC_API_KEY"},
		{name: "claude stored", h: harness.Claude, write: writeToken, age: 10 * 24 * time.Hour,
			stored: true, ok: true, login: "stored token (2026-05-2", setup: SetupOK, level: "ok", text: "on 2026-05-2"},
		{name: "claude stored, expiring", h: harness.Claude, write: writeToken, age: 340 * 24 * time.Hour,
			stored: true, ok: true, login: "stored token (", setup: SetupWarn, level: "warn", text: "expires by "},
		{name: "claude stored, expired", h: harness.Claude, write: writeToken, age: 400 * 24 * time.Hour,
			stored: true, ok: true, login: ", expired?)", setup: SetupWarn, level: "warn", text: "probably expired"},
		{name: "claude stored, unreadable", h: harness.Claude, write: writeGarbage,
			login: "stored token unreadable", setup: SetupMissing, level: "FAIL", text: "stored Claude Code token"},
		{name: "claude none", h: harness.Claude,
			setup: SetupMissing, level: "FAIL", text: "Claude Code"},
		{name: "agy key", h: harness.Antigravity, env: map[string]string{"GEMINI_API_KEY": "AIza-secret"},
			vars: []string{"$GEMINI_API_KEY"}, ok: true, login: "$GEMINI_API_KEY", setup: SetupOK, level: "ok", text: "from the environment: $GEMINI_API_KEY"},
		{name: "agy ADC", h: harness.Antigravity, env: map[string]string{"AGY_ADC_AUTH": "1"}, write: writeAgy,
			vars: []string{"$AGY_ADC_AUTH"}, ok: true, login: "$AGY_ADC_AUTH", setup: SetupOK, level: "warn", text: "from the environment: $AGY_ADC_AUTH"},
		{name: "agy stored", h: harness.Antigravity, write: writeAgy,
			stored: true, ok: true, login: "stored login (", setup: SetupOK, level: "ok", text: "stored by "},
		{name: "agy ADC variables alone", h: harness.Antigravity, env: map[string]string{"GOOGLE_APPLICATION_CREDENTIALS": "/creds/adc.json", "GOOGLE_CLOUD_LOCATION": "eu"},
			setup: SetupMissing, level: "warn", text: "not logged in"},
		{name: "agy none", h: harness.Antigravity,
			setup: SetupMissing, level: "warn", text: "not logged in"},
	} {
		t.Run(c.name, func(t *testing.T) {
			for _, k := range append(append([]string{harness.EnvVar}, claudeAuthVars...), agyAuthVars...) {
				t.Setenv(k, c.env[k])
			}
			a := &App{Paths: config.Paths{Workspace: t.TempDir()}, Sandbox: &sandbox.Config{}, Now: func() time.Time { return now }}
			switch c.write {
			case writeToken:
				a.Now = func() time.Time { return now.Add(-c.age) }
				if err := a.StoreToken(storedTestToken); err != nil {
					t.Fatal(err)
				}
				a.Now = func() time.Time { return now }
			case writeGarbage:
				if err := os.MkdirAll(filepath.Dir(a.Paths.ClaudeToken()), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(a.Paths.ClaudeToken(), []byte("{}"), 0o600); err != nil {
					t.Fatal(err)
				}
			case writeAgy:
				if err := os.MkdirAll(a.Paths.AgyAuthDir(), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(a.Paths.AgyAuthToken(), []byte(`{"token":{"refresh_token":"secret-refresh"}}`), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			l := a.harnessLogin(c.h)
			if strings.Join(l.env, " ") != strings.Join(c.vars, " ") || l.stored != c.stored || l.loggedIn() != c.ok {
				t.Errorf("harnessLogin = %+v", l)
			}
			if c.h == harness.Claude && (l.expired != (c.age >= tokenLifetime) || l.expiring != (c.age >= tokenLifetime-tokenWarnBefore && c.age < tokenLifetime)) {
				t.Errorf("harnessLogin age %v: expired %v, expiring %v", c.age, l.expired, l.expiring)
			}
			if login, ok := a.HarnessLogin(c.h); ok != c.ok || !strings.Contains(login, c.login) {
				t.Errorf("HarnessLogin = %q, %v", login, ok)
			}
			if err := a.harnessLoginErr(c.h); (err == nil) != c.ok {
				t.Errorf("harnessLoginErr = %v", err)
			}

			var item SetupItem
			var chk Check
			if c.h == harness.Claude {
				item, chk = a.setupTokenItem(harness.Claude, "atl"), a.checkClaudeToken()
			} else {
				item = a.setupAgyAuthItem(SetupStatus{Preferred: harness.Antigravity, Atl: "atl"})
				chk = checkAgyAuth(l, nil)
			}
			if item.State != c.setup || !strings.Contains(item.Text, c.text) {
				t.Errorf("setup %+v", item)
			}
			if chk.Level() != c.level || !strings.Contains(chk.Detail, c.text) {
				t.Errorf("doctor %s %q", chk.Level(), chk.Detail)
			}
			// Logged in for one surface is logged in for all (doctor fails
			// only Claude Code's: without a login agy asks for one).
			if (item.State != SetupMissing) != c.ok || (c.h == harness.Claude && (chk.Level() != "FAIL") != c.ok) {
				t.Errorf("surfaces disagree: setup %s, doctor %s, logged in %v", item.State, chk.Level(), c.ok)
			}
			for _, secret := range []string{testToken, storedTestToken, "AIza-secret", "secret-refresh", "/creds/adc.json"} {
				if strings.Contains(item.Text+chk.Detail, secret) {
					t.Errorf("a value shows: %q / %q", item.Text, chk.Detail)
				}
			}
		})
	}
}
