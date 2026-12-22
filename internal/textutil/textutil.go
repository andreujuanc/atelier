// Package textutil holds small string and line helpers that several of atl's
// packages share. It imports nothing from atl, so any package can use it.
package textutil

import (
	"bufio"
	"strings"
	"unicode"
)

// OrDash returns s, or "-" if s is empty.
func OrDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// ShortSHA returns the first 8 characters of a commit id (all of a shorter s).
func ShortSHA(s string) string {
	if len(s) > 8 {
		return s[:8]
	}
	return s
}

// LastLine returns the last non-empty line of s, trimmed ("" if s is all
// whitespace).
func LastLine(s string) string {
	lines := strings.Split(s, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if l := strings.TrimSpace(lines[i]); l != "" {
			return l
		}
	}
	return ""
}

// ShellQuote quotes s as a single POSIX shell word using single quotes,
// always (even when s needs none): gen compares its exact output with the
// hook commands already in a settings file. (tmux has its own quoting, which
// leaves safe words bare.)
func ShellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// Sanitize makes text safe to print on a terminal: tabs become spaces and
// other control characters (ESC, CR, ...) except newlines are dropped.
func Sanitize(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\n':
			return r
		case r == '\t':
			return ' '
		case unicode.IsControl(r):
			return -1
		}
		return r
	}, s)
}

// ReadLine reads the next line from br into buf, its newline included (the
// last line may have none, with io.EOF). A line longer than max is read to
// its end but not kept: tooLong, and line empty.
func ReadLine(br *bufio.Reader, buf []byte, max int) (line []byte, tooLong bool, err error) {
	for {
		chunk, err := br.ReadSlice('\n')
		if !tooLong {
			if len(buf)+len(chunk) > max {
				tooLong, buf = true, buf[:0]
			} else {
				buf = append(buf, chunk...)
			}
		}
		if err != bufio.ErrBufferFull {
			return buf, tooLong, err
		}
	}
}
