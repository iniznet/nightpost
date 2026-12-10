package store

import (
	"errors"
	"testing"
	"time"
)

// R2-4: retention bounds the largest rows this database holds.
func TestSourcemapRetentionKeepsFresh(t *testing.T) {
	st := openSearchStore(t)
	old := time.Now().Add(-48 * time.Hour).Unix()
	fresh := time.Now().Unix()
	if err := st.UpsertSourcemap("api", "v1", "assets/a.js", []byte("gz"), 10, old); err != nil {
		t.Fatalf("old: %v", err)
	}
	if err := st.UpsertSourcemap("api", "v2", "assets/a.js", []byte("gz"), 10, fresh); err != nil {
		t.Fatalf("fresh: %v", err)
	}
	pruned, err := st.PruneSourcemapsBefore(time.Now().Add(-24 * time.Hour))
	if err != nil {
		t.Fatalf("prune: %v", err)
	}
	if pruned != 1 {
		t.Fatalf("pruned %d maps, want 1", pruned)
	}
	if _, err := st.Sourcemap("api", "v2", "assets/a.js"); err != nil {
		t.Errorf("the fresh map was pruned: %v", err)
	}
	if _, err := st.Sourcemap("api", "v1", "assets/a.js"); !errors.Is(err, ErrSourcemapNotFound) {
		t.Errorf("the old map survived: %v", err)
	}
}
