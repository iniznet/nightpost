package web

import (
	"bytes"
	"compress/gzip"
	"net/http"
	"strings"
	"testing"
	"time"
)

// R2-4: symbolication is a render step, scoped to the issue's own project.
// The map below maps app.js line 10, column 5 (0-based 9/4) to src/pay.ts line
// 2, column 3, with the original source bundled.
const testMapDoc = `{"version":3,"file":"app.js","sources":["src/pay.ts"],"sourcesContent":["export const a = 1;\nexport function pay() {\n  return 42;\n}\n"],"names":[],"mappings":";;;;;;;;;IACE"}`

func gzipped(t *testing.T, raw string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write([]byte(raw)); err != nil {
		t.Fatalf("gzip: %v", err)
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	return buf.Bytes()
}

// Guard: a mapped frame renders the original file, line, column, function and
// the surrounding source; the same file in another org stays raw; a share link
// gets the location and not the source.
func TestSourcemapSymbolicatesAtRenderTime(t *testing.T) {
	fx := openMultiServer(t)
	if err := fx.st.UpsertSourcemap("api", "v1.2.3", "assets/app.js", gzipped(t, testMapDoc), int64(len(testMapDoc)), time.Now().Unix()); err != nil {
		t.Fatalf("store map: %v", err)
	}
	payload := map[string]any{
		"message": "boom",
		"stack":   "TypeError: boom\n    at pay (/assets/app.js:10:5)",
		"release": "v1.2.3",
	}
	id, err := fx.st.RecordError("api", "TypeError", "boom", "fp-map", "production", "error", payload)
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	code, body := fx.do(t, "viewer-a@example.com", "/issues/"+itoa(id))
	if code != http.StatusOK {
		t.Fatalf("detail: status %d", code)
	}
	for _, want := range []string{"src/pay.ts:2:3", "pay", "export function pay"} {
		if !strings.Contains(body, want) {
			t.Errorf("the detail page is missing %q", want)
		}
	}

	// The same filename in another org is never symbolicated by this map.
	other, err := fx.st.RecordError("billing", "TypeError", "boom", "fp-map", "production", "error", payload)
	if err != nil {
		t.Fatalf("seed other: %v", err)
	}
	code, foreign := fx.do(t, "viewer-b@example.com", "/issues/"+itoa(other))
	if code != http.StatusOK {
		t.Fatalf("foreign detail: status %d", code)
	}
	if strings.Contains(foreign, "src/pay.ts") {
		t.Error("Org B's issue used Org A's source map")
	}
	if !strings.Contains(foreign, "assets/app.js:10") {
		t.Error("Org B's raw frame is missing")
	}

	// A share link renders the mapped location and never the client's source.
	code, shared := fx.do(t, "", "/share/"+fx.tokenAPI+"/issues/"+itoa(id))
	if code != http.StatusOK {
		t.Fatalf("share detail: status %d", code)
	}
	if !strings.Contains(shared, "src/pay.ts:2:3") {
		t.Error("the share view lost the mapped location")
	}
	if strings.Contains(shared, "export function pay") {
		t.Error("the share view leaked the bundled source")
	}
}
