package workspace

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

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
	quoted := strconv.Quote(value)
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
		i := topLevelKeyLine(lines, "harness")
		if i < 0 {
			return nil, fmt.Errorf("%s: cannot find the harness line to remove; edit it by hand", path)
		}
		if multiLineOpen(lines[i], "") != "" {
			return nil, fmt.Errorf("%s: the harness value spans lines; edit it by hand", path)
		}
		return slices.Delete(lines, i, i+1), nil
	})
}

// editTOML replaces dir's atelier.toml (through a symlink, the file it
// names) with what edit makes of its lines (newlines kept; nil: leave the
// file as it is), given whether it has top-level key key and its line
// ending. The result must parse and read back key as want ("": none).
// A byte order mark and the file's mode are kept; the file is
// written under a temporary name next to it, then renamed.
func editTOML(dir, key, want string, edit func(path string, lines []string, has bool, eol string) ([]string, error)) error {
	path := filepath.Join(dir, File)
	if p, err := filepath.EvalSymlinks(path); err == nil {
		path = p // replace the file, not a link to it
	}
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
	_, has := cur[key]
	lines, err = edit(path, lines, has, eol)
	if err != nil || lines == nil {
		return err
	}
	out := strings.Join(lines, "")
	var c Config
	if _, err := toml.Decode(out, &c); err != nil || getKey(&c, key) != want {
		what := "set " + key + " there"
		if want == "" {
			what = "remove " + key + " there"
		}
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
