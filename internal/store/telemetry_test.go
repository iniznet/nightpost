package store

import (
	"path/filepath"
	"testing"
)

// Guard 4: last-seen survives a restart, and a deleted project takes its row.
func TestProjectTelemetryRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "telemetry.db")
	st, err := Open(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}

	batch := []ProjectTelemetryState{
		{ProjectKey: "alpha", LastErrorAt: 100, LastReleaseAt: 200},
		{ProjectKey: "beta", LastLogAt: 300},
	}
	if err := st.UpsertProjectTelemetryStates(batch); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	st.Close()

	// Reopen: this is the restart the guard is about.
	st, err = Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer st.Close()

	got, err := st.LoadProjectTelemetryStates()
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if got["alpha"].LastErrorAt != 100 || got["alpha"].LastReleaseAt != 200 {
		t.Errorf("alpha lost its timestamps: %+v", got["alpha"])
	}
	if got["beta"].LastLogAt != 300 {
		t.Errorf("beta lost its log time: %+v", got["beta"])
	}

	if err := st.DeleteProjectTelemetry("alpha"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	got, err = st.LoadProjectTelemetryStates()
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if _, ok := got["alpha"]; ok {
		t.Error("a deleted project must not keep a telemetry row")
	}
}
