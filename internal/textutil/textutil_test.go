package textutil

import (
	"bufio"
	"io"
	"strings"
	"testing"
)

func TestOrDash(t *testing.T) {
	if got := OrDash(""); got != "-" {
		t.Errorf(`OrDash("") = %q`, got)
	}
	if got := OrDash("x"); got != "x" {
		t.Errorf(`OrDash("x") = %q`, got)
	}
}

func TestShortSHA(t *testing.T) {
	for in, want := range map[string]string{
		"":                 "",
		"abc":              "abc",
		"0123456789abcdef": "01234567",
		"01234567":         "01234567",
		"012345678":        "01234567",
	} {
		if got := ShortSHA(in); got != want {
			t.Errorf("ShortSHA(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestLastLine(t *testing.T) {
	for in, want := range map[string]string{
		"":                       "",
		" \n\t\n":                "",
		"x\nhttps://u\n\n":       "https://u",
		"a\n  b  \r\n  \n":       "b",
		"one":                    "one",
		"error: first\n  last  ": "last",
	} {
		if got := LastLine(in); got != want {
			t.Errorf("LastLine(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestShellQuote(t *testing.T) {
	for in, want := range map[string]string{
		"":            "''",
		"atl":         "'atl'",
		"/a b/atl":    "'/a b/atl'",
		"it's":        `'it'\''s'`,
		"$HOME;`x`\n": "'$HOME;`x`\n'",
	} {
		if got := ShellQuote(in); got != want {
			t.Errorf("ShellQuote(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestReadLine(t *testing.T) {
	// A 16-byte bufio buffer makes long lines arrive in several chunks.
	br := bufio.NewReaderSize(strings.NewReader("short\n"+strings.Repeat("x", 40)+"\n"+strings.Repeat("y", 20)+"\nlast"), 16)
	type res struct {
		line    string
		tooLong bool
		err     error
	}
	want := []res{
		{"short\n", false, nil},
		{"", true, nil},
		{strings.Repeat("y", 20) + "\n", false, nil},
		{"last", false, io.EOF},
	}
	var buf []byte
	for i, w := range want {
		line, tooLong, err := ReadLine(br, buf[:0], 30)
		buf = line
		if string(line) != w.line || tooLong != w.tooLong || err != w.err {
			t.Errorf("line %d: %q %v %v, want %q %v %v", i, line, tooLong, err, w.line, w.tooLong, w.err)
		}
	}
}

func TestSanitize(t *testing.T) {
	if got, want := Sanitize("a\tb\r\n\x1b]0;x\x07\u009b2Jé"), "a b\n]0;x2Jé"; got != want {
		t.Errorf("Sanitize = %q, want %q", got, want)
	}
}
