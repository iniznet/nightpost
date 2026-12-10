package ingest

import (
	"fmt"
	"testing"
)

// Guard 5: unique bogus slugs must not allocate map entries.
func TestUnknownBucketIsBounded(t *testing.T) {
	m := NewProjectMetrics()
	m.RegisterProject("alpha")

	for i := 0; i < 10_000; i++ {
		m.AuthRejected(fmt.Sprintf("bogus-%d", i))
	}

	if got := m.Tracked(); got != 1 {
		t.Fatalf("tracked %d projects after 10,000 unique slugs, want 1", got)
	}

	var unknown Snapshot
	for _, s := range m.Snapshot() {
		if s.ProjectKey == UnknownProject {
			unknown = s
		}
	}
	if unknown.AuthRejected != 10_000 {
		t.Errorf("unknown bucket holds %d rejections, want 10000", unknown.AuthRejected)
	}
	if unknown.LastAuthRejectAt == 0 {
		t.Error("the unknown bucket must carry a last-reject time")
	}
}

// Guards 1-3: each refusal lands on its project, not on a neighbour.
func TestRefusalsLandOnTheirProject(t *testing.T) {
	m := NewProjectMetrics()
	m.RegisterProject("alpha")
	m.RegisterProject("beta")

	m.AuthRejected("alpha")
	m.CORSRejected("alpha")
	m.RateLimited("beta")

	var alpha, beta Snapshot
	for _, s := range m.Snapshot() {
		switch s.ProjectKey {
		case "alpha":
			alpha = s
		case "beta":
			beta = s
		}
	}
	if alpha.AuthRejected != 1 || alpha.CORSRejected != 1 || alpha.RateLimited != 0 {
		t.Errorf("alpha counters wrong: %+v", alpha)
	}
	if beta.RateLimited != 1 || beta.AuthRejected != 0 {
		t.Errorf("beta counters wrong: %+v", beta)
	}
	if alpha.LastCORSRejectAt == 0 {
		t.Error("a CORS refusal must carry a time")
	}
}

// Guard 4, engine half: acceptance marks the signal and the project dirty,
// and one flush clears the flag.
func TestAcceptedMarksSignalAndDirty(t *testing.T) {
	m := NewProjectMetrics()
	m.RegisterProject("alpha")

	m.Accepted("alpha", SignalError)
	m.Accepted("alpha", SignalRelease)

	dirty := m.Dirty()
	if len(dirty) != 1 {
		t.Fatalf("dirty set = %d, want 1", len(dirty))
	}
	if dirty[0].LastErrorAt == 0 || dirty[0].LastReleaseAt == 0 {
		t.Errorf("both signals must carry a time: %+v", dirty[0])
	}
	if got := m.Dirty(); len(got) != 0 {
		t.Errorf("a second flush re-wrote %d projects, want 0", len(got))
	}

	m.RemoveProject("alpha")
	if got := m.Tracked(); got != 0 {
		t.Errorf("a removed project is still tracked (%d)", got)
	}
}
