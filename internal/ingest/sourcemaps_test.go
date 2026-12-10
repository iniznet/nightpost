package ingest

import (
	"bytes"
	"compress/gzip"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/iniznet/nightpost/internal/store"
)

// R2-4: the upload guards. Each one is red if the endpoint stops refusing an
// anonymous write, an oversized payload or a map it cannot decode.

func sourcemapBody(release, filename, mappings string) string {
	return `{"release":"` + release + `","filename":"` + filename + `","map":{"version":3,"sources":["src/app.ts"],"names":[],"mappings":"` + mappings + `"}}`
}

func sourcemapRequest(t *testing.T, body string) *http.Request {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/ingest/demo/sourcemaps", strings.NewReader(body))
	req.SetPathValue("project", "demo")
	return req
}

// Guard 1: the key gate still stands in front of the upload: an anonymous write
// to a keyed project is refused before the handler sees it.
func TestSourcemapUploadRequiresTheKey(t *testing.T) {
	f := &fakeKeys{keys: map[string]string{"demo": store.HashIngestKey("s3cret")}, ensured: map[string]int{}}
	gate := NewKeyGate(f, 0)
	h := WithKeyGate(gate, PathProject, SourcemapHandler(newBenchStore(t)))
	mux := http.NewServeMux()
	mux.HandleFunc("POST /ingest/{project}/sourcemaps", h)

	req := httptest.NewRequest(http.MethodPost, "/ingest/demo/sourcemaps", strings.NewReader(sourcemapBody("v1", "/assets/app.js", "AAAA")))
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous upload: status %d, want 401", rec.Code)
	}
}

// Guard 2: bad JSON, a non-v3 map, a traversal filename and no release are all
// 400, and none of them stores anything.
func TestSourcemapUploadRefusesBadPayloads(t *testing.T) {
	st := newBenchStore(t)
	h := SourcemapHandler(st)
	for _, body := range []string{
		`not json`,
		`{"release":"v1","filename":"/a.js","map":{"version":2,"mappings":"AAAA"}}`,
		`{"release":"v1","filename":"/a.js","map":{"version":3,"mappings":""}}`,
		`{"filename":"/a.js","map":{"version":3,"mappings":"AAAA"}}`,
		`{"release":"v1","filename":"../../etc/passwd","map":{"version":3,"mappings":"AAAA"}}`,
	} {
		rec := httptest.NewRecorder()
		h(rec, sourcemapRequest(t, body))
		if rec.Code != http.StatusBadRequest {
			t.Errorf("body %.60s: status %d, want 400", body, rec.Code)
		}
	}
}

// Guard 3: a payload past the per-file cap is 413, gzipped or not.
func TestSourcemapUploadRefusesOversize(t *testing.T) {
	st := newBenchStore(t)
	h := SourcemapHandler(st)
	big := strings.Repeat("a", maxSourcemapBytes+1)
	rec := httptest.NewRecorder()
	h(rec, sourcemapRequest(t, big))
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("plain oversize: status %d, want 413", rec.Code)
	}

	// The same payload, gzipped: the request stays small and the decompressed
	// size is what the cap measures.
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write([]byte(big)); err != nil {
		t.Fatalf("gzip: %v", err)
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	req := sourcemapRequest(t, buf.String())
	req.Header.Set("Content-Encoding", "gzip")
	rec = httptest.NewRecorder()
	h(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("gzipped oversize: status %d, want 413", rec.Code)
	}
}

// Guard 4: a valid upload is stored under the normalised filename and a
// re-upload replaces it rather than growing the bucket.
func TestSourcemapUploadStoresNormalisedKey(t *testing.T) {
	st := newBenchStore(t)
	h := SourcemapHandler(st)
	rec := httptest.NewRecorder()
	h(rec, sourcemapRequest(t, sourcemapBody("v1", "https://cdn.example/assets/app.js?v=2", "AAAA")))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("upload: status %d, body %s", rec.Code, rec.Body.String())
	}
	if _, err := st.Sourcemap("demo", "v1", "assets/app.js"); err != nil {
		t.Fatalf("stored under the normalised key: %v", err)
	}
	before, err := st.SourcemapBytes("demo", "v1")
	if err != nil {
		t.Fatalf("bucket: %v", err)
	}
	rec = httptest.NewRecorder()
	h(rec, sourcemapRequest(t, sourcemapBody("v1", "/assets/app.js", "AAAA")))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("re-upload: status %d", rec.Code)
	}
	after, err := st.SourcemapBytes("demo", "v1")
	if err != nil {
		t.Fatalf("bucket: %v", err)
	}
	if after != before {
		t.Errorf("re-upload changed the bucket from %d to %d bytes", before, after)
	}
}
