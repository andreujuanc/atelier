package workspace

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/BurntSushi/toml"

	"github.com/andreujuanc/atelier/internal/harness"
)

// bom is the UTF-8 byte order mark a file may start with.
const bom = "\ufeff"

// SetHarness sets harness = name (a harness name or alias, written as the
// harness's name) in dir's atelier.toml, keeping the rest of the file as
// SetKey does.
func SetHarness(dir, name string) error {
	h, err := harness.Get(name)
	if err != nil {
		return err
	}
	return SetKey(dir, "harness", string(h.Name()))
}

// topKeys are the top-level string keys of atelier.toml SetKey sets.
var topKeys = []string{"repos", "git_config", "context", "tmux_socket", "harness"}

// SetKey sets top-level string key (repos, git_config, context,
// tmux_socket, harness) to value in dir's atelier.toml, keeping the rest
// of the file as it is: the value of a top-level key line is replaced
// (its comment kept), else a line is added before the first key or table,
// above the comment lines right before it but below the header line
// Create writes. Line endings (CRLF) and a byte order mark are kept. The
// file is replaced whole: written under a temporary name next to it, then
// renamed.
func SetKey(dir, key, value string) error {
	if !slices.Contains(topKeys, key) {
		return fmt.Errorf("%s: not a top-level string key of %s", key, File)
	}
	if value == "" || strings.ContainsAny(value, "\r\n") {
		return fmt.Errorf("%s: the value must be one non-empty line", key)
	}
	if !utf8.ValidString(value) {
		return fmt.Errorf("%s: the value is not valid UTF-8, which a TOML string cannot hold", key)
	}
	quoted := tomlString(value)
	return editTOML(dir, key, value, func(path string, lines []string, has bool, eol string) ([]string, error) {
		if has {
			i := topLevelKeyLine(lines, key)
			if i < 0 {
				return nil, fmt.Errorf("%s: cannot find the %s line to replace; edit it by hand", path, key)
			}
			if multiLineOpen(lines[i], "") != "" {
				return nil, fmt.Errorf("%s: the %s value spans lines; edit it by hand", path, key)
			}
			lines[i] = replaceValue(lines[i], quoted)
			return lines, nil
		}
		i := insertLine(lines)
		if i > 0 && !strings.HasSuffix(lines[i-1], "\n") {
			lines[i-1] += eol
		}
		return slices.Insert(lines, i, key+" = "+quoted+eol), nil
	})
}

// UnsetHarness removes the top-level harness line from dir's atelier.toml
// (new sessions then run the harness installed, asking when several are),
// keeping the rest of the file as SetHarness does: the comment lines above
// it stay, a comment at the end of its own line goes with it. Without a
// harness key the file is not touched.
func UnsetHarness(dir string) error {
	return editTOML(dir, "harness", "", func(path string, lines []string, has bool, _ string) ([]string, error) {
		if !has {
			return nil, nil
		}
		i, err := harnessLine(path, lines)
		if err != nil {
			return nil, err
		}
		return slices.Delete(lines, i, i+1), nil
	})
}

// harnessLine returns the index of the top-level harness line of lines
// (the file at path's, newlines kept) to remove; refused (edit it by
// hand) when there is none to find or its value spans lines.
func harnessLine(path string, lines []string) (int, error) {
	i := topLevelKeyLine(lines, "harness")
	if i < 0 {
		return 0, fmt.Errorf("%s: cannot find the harness line to remove; edit it by hand", path)
	}
	if multiLineOpen(lines[i], "") != "" {
		return 0, fmt.Errorf("%s: the harness value spans lines; edit it by hand", path)
	}
	return i, nil
}

// isHarness reports whether v (a decoded harness value of atelier.toml)
// names harness n, by any alias.
func isHarness(v any, n harness.Name) bool {
	s, _ := v.(string)
	h, err := harness.Get(s)
	return err == nil && h.Name() == n
}

// EnableHarness adds the table [harnesses.<name>] (name a harness name or
// alias, written as the harness's name) to dir's atelier.toml, enabling
// it (docs/harness.md); added is false when a table of that harness (by
// any alias) is there already, and the file is then not touched. The
// table goes at the end of the file, after a blank line; the rest is kept
// as SetKey keeps it. Refused when harnesses is set without a
// [harnesses.<name>] header line (an inline table, dotted keys): a table
// after it is not valid TOML 1.0, so the user adds it by hand.
func EnableHarness(dir, name string) (added bool, err error) {
	h, err := harness.Get(name)
	if err != nil {
		return false, err
	}
	n := h.Name()
	err = rewriteTOML(dir, "add [harnesses."+string(n)+"] there", func(c *Config) bool { return slices.Contains(c.Enabled(), n) },
		func(path string, cur map[string]any, lines []string, eol string) ([]string, error) {
			if slices.Contains(enabledIn(cur), n) {
				return nil, nil
			}
			if _, has := cur["harnesses"]; has && !hasHarnessesHeader(lines) {
				// harnesses = {...} or harnesses.x = ...: a [harnesses.<n>]
				// table after it is not TOML 1.0 (or not what was meant).
				return nil, fmt.Errorf("%s: harnesses is set without a [harnesses.<name>] header; add [harnesses.%s] by hand", path, n)
			}
			added = true
			last := len(lines) - 1
			if lines[last] == "" {
				lines = lines[:last] // the empty rest after the last newline
			}
			if k := len(lines); k > 0 {
				if !strings.HasSuffix(lines[k-1], "\n") {
					lines[k-1] += eol
				}
				if strings.TrimSpace(lines[k-1]) != "" {
					lines = append(lines, eol)
				}
			}
			return append(lines, "[harnesses."+string(n)+"]"+eol), nil
		})
	return added && err == nil, err
}

// DisableHarness removes the table [harnesses.<name>] (by any alias) from
// dir's atelier.toml, with its keys; removed is false when there is none.
// The comment lines right above its header go too when a blank line sets
// them apart from what comes before (they are about it; otherwise they
// stay: a commented-out setting of the table before, the file's header
// comment); those right before the next table header stay (they are
// about that one), and so does the rest of the file. A
// table that is not a [harnesses.<name>] header line of its own (an
// inline table, dotted keys), or two tables for it (by its aliases), are
// left for the user to edit by hand. When the default (harness, by any
// alias) is that harness, its line goes too, as UnsetHarness removes it
// (clearedDefault), with or without a table to remove. The file is
// rewritten once: when either part is refused, nothing changes.
func DisableHarness(dir, name string) (removed, clearedDefault bool, err error) {
	h, err := harness.Get(name)
	if err != nil {
		return false, false, err
	}
	n := h.Name()
	err = rewriteTOML(dir, "remove [harnesses."+string(n)+"] there",
		func(c *Config) bool { return !slices.Contains(c.Enabled(), n) && !isHarness(c.Harness, n) },
		func(path string, cur map[string]any, lines []string, _ string) ([]string, error) {
			def := -1 // the default's line, when it is n
			if isHarness(cur["harness"], n) {
				i, err := harnessLine(path, lines)
				if err != nil {
					return nil, err
				}
				def = i
			}
			if slices.Contains(enabledIn(cur), n) {
				var err error
				if lines, err = removeHarnessTable(path, lines, n); err != nil {
					return nil, err
				}
				removed = true
			}
			if def >= 0 {
				// A top-level key line, above every table (and their
				// comments and blank lines removeHarnessTable took): its
				// index still holds.
				lines = slices.Delete(lines, def, def+1)
				clearedDefault = true
			}
			if !removed && !clearedDefault {
				return nil, nil
			}
			return lines, nil
		})
	if err != nil {
		return false, false, err
	}
	return removed, clearedDefault, nil
}

// removeHarnessTable returns lines (the file at path's, newlines kept)
// without the table of harness n, as DisableHarness removes it.
func removeHarnessTable(path string, lines []string, n harness.Name) ([]string, error) {
	heads := harnessHeaderLines(lines, n)
	switch {
	case len(heads) == 0:
		return nil, fmt.Errorf("%s: cannot find the [harnesses.%s] header line to remove; edit it by hand", path, n)
	case len(heads) > 1:
		return nil, fmt.Errorf("%s: %d tables for %s ([harnesses.<name>] by its aliases); remove them by hand", path, len(heads), n)
	}
	i := heads[0]
	j := nextHeaderLine(lines, i+1)
	if j < len(lines) {
		for j > i+1 && strings.HasPrefix(strings.TrimSpace(lines[j-1]), "#") {
			j--
		}
	}
	// The comment lines right above the header are about it when a blank
	// line sets them apart; right after other content they may be a
	// commented-out setting of the table before, and at the top they are
	// the file's header comment: kept.
	k := i
	for k > 0 && strings.HasPrefix(strings.TrimSpace(lines[k-1]), "#") {
		k--
	}
	if k > 0 && strings.TrimSpace(lines[k-1]) == "" {
		i = k
	}
	if j == len(lines) {
		for i > 0 && strings.TrimSpace(lines[i-1]) == "" {
			i-- // no blank lines left at the end
		}
	}
	return slices.Delete(lines, i, j), nil
}

// enabledIn is Config.Enabled of cur, a decoded atelier.toml.
func enabledIn(cur map[string]any) []harness.Name {
	t, _ := cur["harnesses"].(map[string]any)
	c := Config{Harnesses: map[string]HarnessConfig{}}
	for k := range t {
		c.Harnesses[k] = HarnessConfig{}
	}
	return c.Enabled()
}

// harnessHeader matches a [harnesses.<key>] header line: its key bare or
// quoted, a comment after it.
var harnessHeader = regexp.MustCompile(`^\s*\[\s*harnesses\s*\.\s*(?:"([^"]*)"|'([^']*)'|([A-Za-z0-9_-]+))\s*\]\s*(?:#.*)?$`)

// harnessHeaderLines returns the indexes of the lines of lines (a TOML
// file's, newlines kept) that open a table of harness n (by any alias).
// Lines inside multi-line strings are skipped.
func harnessHeaderLines(lines []string, n harness.Name) []int {
	var out []int
	open := ""
	for i, l := range lines {
		if open == "" {
			if m := harnessHeader.FindStringSubmatch(strings.TrimRight(l, "\r\n")); m != nil {
				if h, err := harness.Get(m[1] + m[2] + m[3]); err == nil && h.Name() == n {
					out = append(out, i)
				}
			}
		}
		open = multiLineOpen(l, open)
	}
	return out
}

// harnessesHeader matches a [harnesses] or [harnesses.<key>] header line.
var harnessesHeader = regexp.MustCompile(`^\s*\[\s*harnesses\s*[\].]`)

// hasHarnessesHeader reports whether lines (multi-line strings skipped)
// have a [harnesses] or [harnesses.<key>] header: then harnesses is a
// table a [harnesses.<name>] header may extend.
func hasHarnessesHeader(lines []string) bool {
	open := ""
	for _, l := range lines {
		if open == "" && harnessesHeader.MatchString(l) {
			return true
		}
		open = multiLineOpen(l, open)
	}
	return false
}

// nextHeaderLine returns the index of the first table header line of
// lines from index from on (multi-line strings skipped), else len(lines).
func nextHeaderLine(lines []string, from int) int {
	open := ""
	for i := from; i < len(lines); i++ {
		if open == "" && strings.HasPrefix(strings.TrimSpace(lines[i]), "[") {
			return i
		}
		open = multiLineOpen(lines[i], open)
	}
	return len(lines)
}

// editTOML is rewriteTOML for top-level key key: edit is told whether
// the file has it, and the result must read back key as want ("": none).
func editTOML(dir, key, want string, edit func(path string, lines []string, has bool, eol string) ([]string, error)) error {
	what := "set " + key + " there"
	if want == "" {
		what = "remove " + key + " there"
	}
	return rewriteTOML(dir, what, func(c *Config) bool { return getKey(c, key) == want },
		func(path string, cur map[string]any, lines []string, eol string) ([]string, error) {
			_, has := cur[key]
			return edit(path, lines, has, eol)
		})
}

// rewriteTOML replaces dir's atelier.toml (through a symlink, the file it
// names) with what edit makes of its lines (newlines kept; nil: leave the
// file as it is), given the file as TOML (cur) and its line ending. The
// result must parse and pass ok, else nothing is written and the error
// says atl cannot do what (e.g. "set harness there"). A byte order mark
// and the file's mode are kept; the file is written under a temporary
// name next to it, then renamed. Edits of one file are serialized (in
// this process and across atl processes, e.g. the TUI and atl harness in
// a terminal) by lockDir on its directory, so none is lost.
func rewriteTOML(dir, what string, ok func(*Config) bool, edit func(path string, cur map[string]any, lines []string, eol string) ([]string, error)) error {
	path := filepath.Join(dir, File)
	if p, err := filepath.EvalSymlinks(path); err == nil {
		path = p // replace the file, not a link to it
	}
	unlock, err := lockDir(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer unlock()
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	text, hadBOM := strings.CutPrefix(string(data), bom)
	var cur map[string]any
	if _, err := toml.Decode(text, &cur); err != nil {
		return fmt.Errorf("parse %s: %w", path, err)
	}
	lines := strings.SplitAfter(text, "\n")
	eol := "\n"
	if strings.HasSuffix(lines[0], "\r\n") {
		eol = "\r\n"
	}
	lines, err = edit(path, cur, lines, eol)
	if err != nil || lines == nil {
		return err
	}
	out := strings.Join(lines, "")
	var c Config
	if _, err := toml.Decode(out, &c); err != nil || !ok(&c) {
		return fmt.Errorf("%s: cannot %s (the result would not read back: %v); edit it by hand", path, what, err)
	}
	if hadBOM {
		out = bom + out
	}
	mode := os.FileMode(0o644)
	if fi, err := os.Stat(path); err == nil {
		mode = fi.Mode().Perm()
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), tmpPrefix+"*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // a no-op once renamed
	_, err = writeFile(tmp, []byte(out))
	if err == nil {
		err = tmp.Chmod(mode)
	}
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// tomlLockWait is how long rewriteTOML waits for another edit of the same
// atelier.toml to finish (each takes milliseconds).
var tomlLockWait = 5 * time.Second

// lockDir takes an exclusive flock on directory dir, waiting up to
// tomlLockWait; the returned func releases it. The directory, not the
// file, is locked: the rename that replaces the file replaces its inode,
// so a lock on it would not keep the next edit from reading the old one.
// Where dir cannot be opened or locked (a file system without flock on
// directories) the edit goes ahead unlocked, as it would without the lock.
func lockDir(dir string) (func(), error) {
	f, err := os.Open(dir)
	if err != nil {
		return func() {}, nil
	}
	deadline := time.Now().Add(tomlLockWait)
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return func() {
				_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
				f.Close()
			}, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EINTR) {
			f.Close()
			return func() {}, nil
		}
		if time.Now().After(deadline) {
			f.Close()
			return nil, fmt.Errorf("%s is being edited by another atl (lock %s): %w", File, dir, os.ErrDeadlineExceeded)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// insertLine returns where in lines (a TOML file's, newlines kept) a new
// top-level key goes: before the first key or table, above the comment
// lines right before it (they are about it) but below the first line when
// that is the header Create writes; at the end when there is no key.
func insertLine(lines []string) int {
	isComment := func(l string) bool { return strings.HasPrefix(strings.TrimSpace(l), "#") }
	first := slices.IndexFunc(lines, func(l string) bool { return strings.TrimSpace(l) != "" && !isComment(l) })
	if first < 0 {
		if n := len(lines); lines[n-1] == "" {
			return n - 1 // before the empty rest after the last newline
		}
		return len(lines)
	}
	i := first
	for i > 0 && isComment(lines[i-1]) {
		i--
	}
	if i == 0 && first > 0 && strings.HasPrefix(lines[0], "# atelier workspace ") {
		i = 1
	}
	return i
}

// replaceValue returns line, a key = "string" line, with the string
// replaced by value, keeping what is around it (the key, spacing, a
// comment, the line ending).
func replaceValue(line, value string) string {
	eq := strings.Index(line, "=") // the key is a bare or quoted harness
	start := eq + 1
	for start < len(line) && (line[start] == ' ' || line[start] == '\t') {
		start++
	}
	end := len(strings.TrimRight(line, "\r\n"))
	if n := stringLen(line[start:]); n > 0 {
		end = start + n
	} else if c := strings.Index(line[start:], "#"); c >= 0 {
		end = start + c
	}
	return line[:start] + value + line[end:]
}

// stringLen returns the length of the one-line TOML string s starts with,
// quotes included, or 0.
func stringLen(s string) int {
	if s == "" || (s[0] != '"' && s[0] != '\'') {
		return 0
	}
	for i := 1; i < len(s); i++ {
		switch {
		case s[0] == '"' && s[i] == '\\':
			i++
		case s[i] == s[0]:
			return i + 1
		}
	}
	return 0
}

// topLevelKeyLine returns the index of the line of lines (a TOML file's,
// newlines kept) that sets top-level key key, or -1. Lines inside
// multi-line strings are skipped; the first table header ends the top
// level.
func topLevelKeyLine(lines []string, key string) int {
	re := regexp.MustCompile(`^\s*(` + regexp.QuoteMeta(key) + `|"` + regexp.QuoteMeta(key) + `"|'` + regexp.QuoteMeta(key) + `')\s*=`)
	open := "" // the delimiter of the multi-line string the line starts in
	for i, l := range lines {
		if open == "" {
			if strings.HasPrefix(strings.TrimSpace(l), "[") {
				return -1
			}
			if re.MatchString(l) {
				return i
			}
		}
		open = multiLineOpen(l, open)
	}
	return -1
}

// multiLineOpen returns the delimiter (three double or three single
// quotes) of the multi-line string TOML line l ends in, given the one it
// starts in (open, "" for none), or "". One-line strings and comments are
// skipped, so a delimiter inside them does not count.
func multiLineOpen(l, open string) string {
	for i := 0; i < len(l); {
		if open != "" {
			j := strings.Index(l[i:], open)
			if open == `"""` {
				for j > 0 && escaped(l[i:], j) {
					k := strings.Index(l[i+j+1:], open)
					if k < 0 {
						j = -1
						break
					}
					j += 1 + k
				}
			}
			if j < 0 {
				return open
			}
			i += j + 3
			open = ""
			continue
		}
		switch c := l[i]; {
		case c == '#':
			return ""
		case strings.HasPrefix(l[i:], `"""`), strings.HasPrefix(l[i:], `'''`):
			open = l[i : i+3]
			i += 3
		case c == '"' || c == '\'':
			n := stringLen(l[i:])
			if n == 0 {
				return "" // unterminated: not valid TOML anyway
			}
			i += n
		default:
			i++
		}
	}
	return open
}

// escaped reports whether s[j] follows an odd number of backslashes.
func escaped(s string, j int) bool {
	n := 0
	for j-n > 0 && s[j-n-1] == '\\' {
		n++
	}
	return n%2 == 1
}

// harnessKeys are the keys of a [harnesses.<name>] table, in the order
// SetHarnessSettings adds them.
var harnessKeys = []string{"model", "args", "env"}

// SetHarnessSettings sets harness name's settings (a name or alias) to s
// in its [harnesses.<name>] table in dir's atelier.toml, which must be
// there (EnableHarness adds it). Each of model, args and env that changes
// is replaced where it is (its line, or the lines of a value over
// several), added after the table's last key when new, and removed when s
// has none (a comment on its line goes with it, those above it stay); a
// key that does not change, the table's comments and the rest of the file
// are kept as SetKey keeps them. A value is written on one line:
// model = "…", args = ["…", …], env = { KEY = "…", … } (sorted). Left to
// edit by hand: a table that is not a [harnesses.<name>] header line of
// its own (an inline table, dotted keys), two by its aliases, and a key
// set elsewhere than on lines of its own in it (env as a
// [harnesses.<name>.env] table or env.KEY dotted keys).
func SetHarnessSettings(dir, name string, s harness.Settings) error {
	h, err := harness.Get(name)
	if err != nil {
		return err
	}
	n := h.Name()
	return rewriteTOML(dir, "set the settings of [harnesses."+string(n)+"] there",
		func(c *Config) bool { return slices.Contains(c.Enabled(), n) && c.Settings(n).Equal(s) },
		func(path string, cur map[string]any, lines []string, eol string) ([]string, error) {
			if !slices.Contains(enabledIn(cur), n) {
				return nil, fmt.Errorf("%s: no [harnesses.%s] table: enable %s first", path, n, harness.Label(n))
			}
			heads := harnessHeaderLines(lines, n)
			switch {
			case len(heads) == 0:
				return nil, fmt.Errorf("%s: harness %s is set without a [harnesses.%s] header line of its own; edit its settings by hand", path, n, n)
			case len(heads) > 1:
				return nil, fmt.Errorf("%s: %d tables for %s ([harnesses.<name>] by its aliases); keep one", path, len(heads), n)
			}
			i := heads[0]
			j := nextHeaderLine(lines, i+1)
			var all, own Config
			if _, err := toml.Decode(strings.Join(lines, ""), &all); err != nil {
				return nil, fmt.Errorf("parse %s: %w", path, err)
			}
			if _, err := toml.Decode(strings.Join(lines[i:j], ""), &own); err != nil {
				return nil, fmt.Errorf("%s: the settings of [harnesses.%s] are not where atl can edit them (%v); edit them by hand", path, n, err)
			}
			old := all.Settings(n)
			if !own.Settings(n).Equal(old) {
				return nil, fmt.Errorf("%s: some settings of [harnesses.%s] are set outside its table (a [harnesses.%s.env] table?); edit them by hand", path, n, n)
			}
			if old.Equal(s) {
				return nil, nil
			}
			// Whether the table sets each key now.
			had := map[string]bool{"model": old.Model != "", "args": len(old.Args) > 0, "env": len(old.Env) > 0}
			want := map[string]string{} // the new value of each key that changes ("": none)
			if s.Model != old.Model {
				want["model"] = ""
				if s.Model != "" {
					want["model"] = tomlString(s.Model)
				}
			}
			if !slices.Equal(s.Args, old.Args) {
				want["args"] = ""
				if len(s.Args) > 0 {
					want["args"] = tomlArray(s.Args)
				}
			}
			if !maps.Equal(s.Env, old.Env) {
				want["env"] = ""
				if len(s.Env) > 0 {
					want["env"] = tomlInlineTable(s.Env)
				}
			}
			var adds []string
			type span struct {
				key      string
				from, to int
			}
			var spans []span
			for _, k := range harnessKeys {
				if _, ok := want[k]; !ok {
					continue
				}
				from, to, err := keyLines(lines, i+1, j, k)
				switch {
				case err != nil:
					return nil, fmt.Errorf("%s: [harnesses.%s] %s: %v; edit it by hand", path, n, k, err)
				case from >= 0:
					spans = append(spans, span{k, from, to})
				case had[k]:
					return nil, fmt.Errorf("%s: [harnesses.%s] %s: cannot find the line that sets it (dotted keys?); edit it by hand", path, n, k)
				case want[k] != "":
					adds = append(adds, k+" = "+want[k]+eol)
				}
			}
			end := tableEnd(lines, i, j)
			if len(adds) > 0 {
				if !strings.HasSuffix(lines[end-1], "\n") {
					lines[end-1] += eol
				}
				lines = slices.Insert(lines, end, adds...)
			}
			// Bottom up (all of them are above end), so that the indexes of
			// what is above stay.
			slices.SortFunc(spans, func(a, b span) int { return b.from - a.from })
			for _, sp := range spans {
				k := sp.key
				if want[k] == "" {
					lines = slices.Delete(lines, sp.from, sp.to)
					continue
				}
				first, last := lines[sp.from], lines[sp.to-1]
				eq := strings.Index(first, "=")
				line := strings.TrimRight(first[:eq], " \t") + " = " + want[k]
				if c := commentAt(last); c >= 0 {
					line += " " + strings.TrimRight(last[c:], "\r\n")
				}
				if strings.HasSuffix(last, "\n") {
					line += eol
				}
				lines = slices.Replace(lines, sp.from, sp.to, line)
			}
			return lines, nil
		})
}

// keyLines returns the lines [from, to) of lines[start:end] (a table's
// keys, newlines kept) that set key: the line it starts on and those its
// value goes on over; from is -1 when no line sets it. A value that does
// not end within them is an error.
func keyLines(lines []string, start, end int, key string) (from, to int, err error) {
	re := regexp.MustCompile(`^\s*(` + regexp.QuoteMeta(key) + `|"` + regexp.QuoteMeta(key) + `"|'` + regexp.QuoteMeta(key) + `')\s*=`)
	open := ""
	for i := start; i < end; i++ {
		if open == "" && re.MatchString(lines[i]) {
			// The value ends on the first line through which the lines
			// read as TOML.
			for k := i + 1; k <= end; k++ {
				var v map[string]any
				if _, err := toml.Decode(strings.Join(lines[i:k], ""), &v); err == nil {
					return i, k, nil
				}
			}
			return -1, -1, errors.New("cannot tell where its value ends")
		}
		open = multiLineOpen(lines[i], open)
	}
	return -1, -1, nil
}

// tableEnd returns where a key added to the table whose header is line i
// (and the next header line j) goes: after its last line that is not
// blank or a comment, so that the comments before the next table stay
// with it; right after the header when it has no key.
func tableEnd(lines []string, i, j int) int {
	end := i + 1
	open := ""
	for k := i + 1; k < j; k++ {
		t := strings.TrimSpace(lines[k])
		if open != "" || (t != "" && !strings.HasPrefix(t, "#")) {
			end = k + 1
		}
		open = multiLineOpen(lines[k], open)
	}
	return end
}

// commentAt returns where the comment of TOML line l starts (strings
// skipped), or -1.
func commentAt(l string) int {
	for i := 0; i < len(l); {
		switch c := l[i]; {
		case c == '#':
			return i
		case strings.HasPrefix(l[i:], `"""`), strings.HasPrefix(l[i:], `'''`):
			j := strings.Index(l[i+3:], l[i:i+3])
			if j < 0 {
				return -1
			}
			i += j + 6
		case c == '"' || c == '\'':
			n := stringLen(l[i:])
			if n == 0 {
				return -1
			}
			i += n
		default:
			i++
		}
	}
	return -1
}

// tomlString is s as a TOML basic string: quotes, backslashes and control
// characters escaped, the rest as it is.
func tomlString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch {
		case r == '"' || r == '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\t':
			b.WriteString(`\t`)
		case r == '\r':
			b.WriteString(`\r`)
		case r < 0x20 || r == 0x7f:
			fmt.Fprintf(&b, `\u%04x`, r)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

// tomlArray is ss as a one-line TOML array of strings.
func tomlArray(ss []string) string {
	q := make([]string, len(ss))
	for i, s := range ss {
		q[i] = tomlString(s)
	}
	return "[" + strings.Join(q, ", ") + "]"
}

// tomlInlineTable is m as a one-line TOML inline table of strings, its
// keys (variable names: bare keys) sorted.
func tomlInlineTable(m map[string]string) string {
	var kv []string
	for _, k := range slices.Sorted(maps.Keys(m)) {
		kv = append(kv, k+" = "+tomlString(m[k]))
	}
	return "{ " + strings.Join(kv, ", ") + " }"
}
