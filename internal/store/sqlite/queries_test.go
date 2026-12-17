package sqlite_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode"
)

// TestQueriesHaveNoQuotesInComments enforces the rule CLAUDE.md states
// for the sqlc query files: no quote characters inside a `--` comment.
//
// This is the rule as first written, after an August 2026 incident blamed
// on an apostrophe. That trigger has never been reproduced, on sqlc 1.28
// or 1.31; the one that has is TestQueriesAreASCII below. The quote check
// stays because it is cheap and the incident was real, even if its stated
// cause may not have been.
func TestQueriesHaveNoQuotesInComments(t *testing.T) {
	files, err := filepath.Glob("queries/*.sql")
	if err != nil {
		t.Fatal(err)
	}
	if len(files) == 0 {
		t.Fatal("no query files found; if queries/ moved, update this test rather than deleting it")
	}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for i, line := range strings.Split(string(b), "\n") {
			if c, ok := sqlComment(line); ok && strings.ContainsAny(c, `'"`) {
				t.Errorf("%s:%d: quote character in a SQL comment: %q", f, i+1, strings.TrimSpace(c))
			}
		}
	}
}

// sqlComment returns the text after the first `--` on a line that is not
// inside a single- or double-quoted literal, so a literal such as
// strftime('%Y-%m-%d') is not mistaken for a comment.
func sqlComment(line string) (string, bool) {
	var quote rune
	for i, r := range line {
		switch {
		case quote != 0:
			if r == quote {
				quote = 0
			}
		case r == '\'' || r == '"':
			quote = r
		case r == '-' && strings.HasPrefix(line[i:], "--"):
			return line[i+2:], true
		}
	}
	return "", false
}

// TestQueriesAreASCII pins the sqlc offset bug that was actually
// reproduced. A non-ASCII character in a query file — an em dash in a
// comment was enough — shifts every byte offset after it, and sqlc's
// rewrite of sqlc.arg() into a numbered parameter then lands a few bytes
// off. In every reproduced case sqlc refused the edited query, but nothing
// guarantees a shifted edit cannot happen to parse, which would generate
// wrong SQL silently — the failure the original rule describes. A query
// using only bare `?` parameters is not rewritten, which is how the files
// carried em dashes for months without harm: the first sqlc.arg query
// after one is what breaks.
func TestQueriesAreASCII(t *testing.T) {
	files, err := filepath.Glob("queries/*.sql")
	if err != nil {
		t.Fatal(err)
	}
	if len(files) == 0 {
		t.Fatal("no query files found; if queries/ moved, update this test rather than deleting it")
	}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for i, line := range strings.Split(string(b), "\n") {
			for _, r := range line {
				if r > unicode.MaxASCII {
					t.Errorf("%s:%d: non-ASCII character %q; sqlc misplaces sqlc.arg rewrites after one", f, i+1, r)
					break
				}
			}
		}
	}
}

func TestSQLComment(t *testing.T) {
	for _, tc := range []struct {
		line, want string
		ok         bool
	}{
		{"-- plain comment", " plain comment", true},
		{"SELECT 1; -- trailing", " trailing", true},
		{"SET x = strftime('%Y-%m-%d--x','now')", "", false},
		{"SET x = '--' -- after a literal", " after a literal", true},
		{"SELECT 1;", "", false},
	} {
		got, ok := sqlComment(tc.line)
		if got != tc.want || ok != tc.ok {
			t.Errorf("sqlComment(%q) = %q, %v; want %q, %v", tc.line, got, ok, tc.want, tc.ok)
		}
	}
}
