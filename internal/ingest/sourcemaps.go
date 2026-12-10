package ingest

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/iniznet/nightpost/internal/sourcemap"
	"github.com/iniznet/nightpost/internal/store"
)

// R2-4: the source map upload. One POST per asset per release, addressed to
// /ingest/{project}/sourcemaps and authenticated by the project key, exactly
// like every other ingest route.

const (
	// maxSourcemapBytes is the uncompressed cap for ONE file. A minified bundle's
	// map is usually 1-3 MB; five is generous and still bounded.
	maxSourcemapBytes = 5 << 20
	// maxSourcemapBucketBytes is the cap for one (project, release) bucket, so a
	// single bad automation cannot fill the volume with maps nobody reads.
	maxSourcemapBucketBytes = 25 << 20
	// maxSourcemapUploadBody bounds the request before it is decompressed.
	maxSourcemapUploadBody = 8 << 20
)

// sourcemapPayload is the upload document: a release, a filename and the v3 map
// itself.
type sourcemapPayload struct {
	Release  string          `json:"release"`
	Filename string          `json:"filename"`
	Map      json.RawMessage `json:"map"`
}

// SourcemapHandler stores one gzipped source map. It refuses with 401 upstream
// (the key gate), 400 for a body or a map it cannot read, and 413 for a payload
// past either cap.
func SourcemapHandler(st *store.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		project := r.PathValue("project")
		if project == "" {
			project = "default"
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxSourcemapUploadBody)
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "payload too large", http.StatusRequestEntityTooLarge)
			return
		}
		if strings.EqualFold(r.Header.Get("Content-Encoding"), "gzip") {
			dec, gerr := gzip.NewReader(bytes.NewReader(body))
			if gerr != nil {
				http.Error(w, "malformed gzip body", http.StatusBadRequest)
				return
			}
			defer dec.Close()
			unzipped, rerr := io.ReadAll(io.LimitReader(dec, maxSourcemapBytes+1))
			if rerr != nil {
				http.Error(w, "malformed gzip body", http.StatusBadRequest)
				return
			}
			if len(unzipped) > maxSourcemapBytes {
				http.Error(w, "source map exceeds the per-file cap", http.StatusRequestEntityTooLarge)
				return
			}
			body = unzipped
		}
		if len(body) > maxSourcemapBytes {
			http.Error(w, "source map exceeds the per-file cap", http.StatusRequestEntityTooLarge)
			return
		}

		var p sourcemapPayload
		if err := json.Unmarshal(body, &p); err != nil {
			http.Error(w, "malformed json", http.StatusBadRequest)
			return
		}
		release := strings.TrimSpace(p.Release)
		if release == "" || len(release) > 128 {
			http.Error(w, "release is required", http.StatusBadRequest)
			return
		}
		filename, ferr := sourcemap.NormalizeFilename(p.Filename)
		if ferr != nil {
			http.Error(w, ferr.Error(), http.StatusBadRequest)
			return
		}
		if len(p.Map) == 0 || len(p.Map) > maxSourcemapBytes {
			http.Error(w, "map is required", http.StatusBadRequest)
			return
		}
		// The map is validated before it is stored: a corrupt upload is refused
		// here, so the reader never has to guess whether a failure is its own.
		if _, err := sourcemap.Parse(p.Map); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}

		stored, err := gzipBytes(p.Map)
		if err != nil {
			http.Error(w, "compress source map", http.StatusInternalServerError)
			return
		}
		// The bucket cap is measured on UNCOMPRESSED size: that is the number the
		// reader cares about, and gzip ratios vary enough to hide a huge map.
		have, err := st.SourcemapBytes(project, release)
		if err != nil {
			http.Error(w, "source map bucket", http.StatusInternalServerError)
			return
		}
		previous := int64(0)
		if old, oerr := st.Sourcemap(project, release, filename); oerr == nil {
			// A re-upload replaces its own previous contribution.
			if raw, derr := gunzipLen(old); derr == nil {
				previous = raw
			}
		}
		if have-previous+int64(len(p.Map)) > maxSourcemapBucketBytes {
			http.Error(w, "release bucket exceeds the 25 MB cap", http.StatusRequestEntityTooLarge)
			return
		}
		if err := st.UpsertSourcemap(project, release, filename, stored, int64(len(p.Map)), time.Now().Unix()); err != nil {
			http.Error(w, "store source map: "+err.Error(), http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusAccepted)
	}
}

// gzipBytes compresses one map for storage.
func gzipBytes(raw []byte) ([]byte, error) {
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(raw); err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// gunzipLen reports how many uncompressed bytes one stored blob holds, so a
// re-upload can be weighed against the bucket cap without keeping the size in a
// second column.
func gunzipLen(gz []byte) (int64, error) {
	zr, err := gzip.NewReader(bytes.NewReader(gz))
	if err != nil {
		return 0, err
	}
	defer zr.Close()
	n, err := io.Copy(io.Discard, zr)
	return n, err
}
