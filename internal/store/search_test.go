package store

import (
	"strings"
	"testing"
)

// R2-3: the FTS5 search guards. Each one is red if the index stops answering or
// starts costing ingest writes.

func openSearchStore(t *testing.T) *Store {
	t.Helper()
	st, err := Open(t.TempDir() + "/search.db")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

// Guard 1: a query matches the exception class and the title.
func TestIssueSearchMatchesClassAndTitle(t *testing.T) {
	st := openSearchStore(t)
	if _, err := st.RecordError("api", "TypeError", "checkout total was undefined", "fp-1", "production", "error", nil); err != nil {
		t.Fatalf("record: %v", err)
	}
	if _, err := st.RecordError("api", "QueryException", "payments ledger locked", "fp-2", "production", "error", nil); err != nil {
		t.Fatalf("record: %v", err)
	}
	for _, c := range []struct{ query, want string }{
		{"TypeError", "TypeError"},
		{"payments", "payments ledger locked"},
		{"Type", "TypeError"}, // prefix, the behaviour the LIKE branch had
	} {
		list, err := st.Issues(IssueQuery{Q: c.query, Limit: 50})
		if err != nil {
			t.Fatalf("search %q: %v", c.query, err)
		}
		if len(list) != 1 || !strings.Contains(list[0].Title+list[0].ExceptionClass, c.want) {
			t.Errorf("search %q = %d rows, want 1 matching %q", c.query, len(list), c.want)
		}
	}
}

// Guard 2: operator punctuation cannot raise a syntax error, and a query made
// only of punctuation still answers instead of failing.
func TestIssueSearchSurvivesPunctuation(t *testing.T) {
	st := openSearchStore(t)
	if _, err := st.RecordError("api", "TypeError", `foo"bar* exploded`, "fp-1", "production", "error", nil); err != nil {
		t.Fatalf("record: %v", err)
	}
	for _, q := range []string{`TypeError: foo"bar*`, `-foo OR bar`, `("unclosed`, `NEAR(a b)`, `***`, `:`} {
		if _, err := st.Issues(IssueQuery{Q: q, Limit: 10}); err != nil {
			t.Errorf("search %q raised %v", q, err)
		}
	}
	// The words inside the punctuation still find the row.
	list, err := st.Issues(IssueQuery{Q: `foo"bar*`, Limit: 10})
	if err != nil || len(list) != 1 {
		t.Fatalf("search through punctuation = %d rows, err %v", len(list), err)
	}
}

// Guard 3: the index syncs on the columns a search reads and on nothing else.
// A bare UPDATE trigger would write to the index on every ingested occurrence.
func TestIssueSearchTriggerNamesItsColumns(t *testing.T) {
	st := openSearchStore(t)
	var sql string
	if err := st.rdb.QueryRow(`SELECT sql FROM sqlite_master WHERE type = 'trigger' AND name = 'issues_fts_au'`).Scan(&sql); err != nil {
		t.Fatalf("read trigger: %v", err)
	}
	for _, want := range []string{"UPDATE OF title, exception_class, channel"} {
		if !strings.Contains(sql, want) {
			t.Errorf("the update trigger lost %q: %s", want, sql)
		}
	}
	// An ingest bump touches count and last_seen_at, so the index must still
	// answer for the row afterwards.
	if _, err := st.RecordError("api", "TypeError", "boom", "fp-1", "production", "error", nil); err != nil {
		t.Fatalf("first: %v", err)
	}
	if _, err := st.RecordError("api", "TypeError", "boom", "fp-1", "production", "error", nil); err != nil {
		t.Fatalf("second: %v", err)
	}
	list, err := st.Issues(IssueQuery{Q: "TypeError", Limit: 10})
	if err != nil || len(list) != 1 {
		t.Fatalf("after a second occurrence: %d rows, err %v", len(list), err)
	}
	if list[0].Count != 2 {
		t.Errorf("count = %d, want 2", list[0].Count)
	}
}
