package store

import (
	"regexp"
	"strings"
)

// R2-3: one place turns a reader's search text into an FTS5 MATCH expression.
//
// A raw query is an operator soup: `-`, `*`, `:`, `"`, `(` and the bare word OR
// are all syntax to FTS5, so passing the text through is how a search box turns
// into a 500. Tokenising and quoting is the fix, and it is also what keeps the
// prefix behaviour the LIKE branch had.

// ftsTokenRe matches the characters FTS5's default tokenizer keeps for ASCII
// text. Everything else is punctuation and is dropped.
var ftsTokenRe = regexp.MustCompile(`[A-Za-z0-9_]+`)

// ftsMatchTokens caps how many tokens one query may drive: a wall of words is a
// scan dressed up as a search.
const ftsMatchTokens = 8

// ftsMatchQuery returns a MATCH expression that cannot raise a syntax error.
// Every token is quoted and made a prefix query, so "Type" still finds
// "TypeError" the way the LIKE branch did. ok is false for a query with no
// letter or digit, and the caller keeps its LIKE fallback.
func ftsMatchQuery(raw string) (match string, ok bool) {
	tokens := ftsTokenRe.FindAllString(raw, ftsMatchTokens)
	if len(tokens) == 0 {
		return "", false
	}
	parts := make([]string, len(tokens))
	for i, tok := range tokens {
		parts[i] = `"` + tok + `"*`
	}
	return strings.Join(parts, " AND "), true
}
