package sourcemap

import (
	"testing"
)

// R2-4: the decoder guards. Each assertion is a hand-decoded VLQ string, so a
// regression in the base64-VLQ reader fails here rather than in a browser.

func mustParse(t *testing.T, doc string) *Map {
	t.Helper()
	m, err := Parse([]byte(doc))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	return m
}

// Guard 1: a multi-line map with names and bundled sources resolves every line.
func TestParseResolvesMultiLineMap(t *testing.T) {
	m := mustParse(t, `{
		"version": 3,
		"file": "app.js",
		"sources": ["src/app.ts", "src/pay.ts"],
		"sourcesContent": ["const a = 1;\nconst b = 2;\nconst c = 3;\nconst d = 4;\nconst e = 5;", "export function pay() {}\n"],
		"names": ["pay"],
		"mappings": "AAAAA;AACA"
	}`)
	if len(m.Sources) != 2 || m.File != "app.js" {
		t.Fatalf("sources = %v, file = %q", m.Sources, m.File)
	}
	// Line 0, column 0 -> first segment: source 0, original line 0, name 0.
	r, ok := m.Resolve(0, 0)
	if !ok {
		t.Fatal("line 0 did not resolve")
	}
	if r.File != "src/app.ts" || r.Line != 1 || r.Col != 1 || r.Func != "pay" {
		t.Fatalf("resolved = %+v", r)
	}
	if len(r.Context) != 3 || !r.Context[0].Hit || r.Context[0].Text != "const a = 1;" {
		t.Fatalf("context = %+v", r.Context)
	}
	// Line 1 resolves one line further down the same source.
	r2, ok := m.Resolve(1, 0)
	if !ok || r2.Line != 2 || r2.File != "src/app.ts" {
		t.Fatalf("line 1 resolved = %+v (ok %v)", r2, ok)
	}
}

// Guard 2: a column past the last segment resolves to the nearest one before it.
func TestResolveFindsNearestPrecedingSegment(t *testing.T) {
	m := mustParse(t, `{"version":3,"sources":["a.ts"],"names":[],"mappings":"AAAA,IAAA"}`)
	// "IAAA": genCol delta 4, then three zero deltas -> a second segment at
	// column 4 that still points at original line 1, column 1.
	r, ok := m.Resolve(0, 9)
	if !ok {
		t.Fatal("column 9 did not resolve")
	}
	if r.Col != 1 {
		t.Fatalf("resolved col = %d, want 1", r.Col)
	}
	if _, ok := m.Resolve(3, 0); ok {
		t.Fatal("a line with no segment resolved")
	}
}

// Guard 3: a broken payload is an error, never a panic or a silent zero.
func TestParseRefusesBrokenMaps(t *testing.T) {
	for _, doc := range []string{
		`not json`,
		`{"version":2,"mappings":"AAAA"}`,
		`{"version":3,"mappings":""}`,
		`{"version":3,"mappings":"!!!!"}`,
		`{"version":3,"mappings":"AA"}`,
	} {
		if _, err := Parse([]byte(doc)); err == nil {
			t.Errorf("Parse(%q) succeeded", doc)
		}
	}
}

// Guard 4: filenames normalise to one canonical path, and traversal is refused.
func TestNormalizeFilename(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"/assets/app.js", "assets/app.js"},
		{"https://cdn.example/assets/app.js?v=3#x", "assets/app.js"},
		{"  /assets/./app.js  ", "assets/app.js"},
		{"~/assets/app.js", "~/assets/app.js"},
	} {
		got, err := NormalizeFilename(c.in)
		if err != nil || got != c.want {
			t.Errorf("NormalizeFilename(%q) = %q, %v; want %q", c.in, got, err, c.want)
		}
	}
	for _, bad := range []string{"", "/", "../../etc/passwd", "https://cdn.example"} {
		if got, err := NormalizeFilename(bad); err == nil {
			t.Errorf("NormalizeFilename(%q) = %q, want an error", bad, got)
		}
	}
}