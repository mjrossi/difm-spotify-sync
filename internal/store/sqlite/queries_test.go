package sqlite_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestQueriesHaveNoQuotesInComments enforces the rule CLAUDE.md states
// for the sqlc query files: no quote characters inside a `--` comment.
//
// sqlc v1.28 once lexed such a quote as the start of a string literal,
// shifting every offset after it and truncating the generated SQL of
// that query and the next. The result compiled and failed only at
// runtime, with "SQL logic error: incomplete input", from generated code
// nobody reads. Minimal reproductions of the documented shape no longer
// trigger it on 1.28 or 1.31, so the exact trigger is unknown — which is
// the reason to keep the rule rather than drop it, and to enforce it here
// rather than trust a paragraph to be remembered.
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
