package warp

import (
	"testing"

	"nuxk.dev/horizon/core/internal/plane"
)

func TestProfileChecksKeepLastObservationAcrossTransportChanges(t *testing.T) {
	m := New(nil, nil, plane.WarpUSQUE)
	m.rememberProfileCheck("first", "1", true)
	m.generation = 2
	m.rememberProfileCheck("first", "1", false)
	m.state.Pending = true
	m.rememberProfileCheck("second", "2", true)
	if _, recorded := m.ProfileStatus().ProfileChecks["second"]; recorded {
		t.Fatal("probe recorded during a transition")
	}
	m.state.Pending = false
	m.rememberProfileCheck("second", "2", false)

	checks := m.ProfileStatus().ProfileChecks
	if len(checks) != 2 || !checks["first"].OK || checks["first"].At == 0 ||
		checks["second"].OK || checks["second"].At == 0 {
		t.Fatalf("wrong checks: %+v", checks)
	}
	delete(checks, "first")
	if !m.ProfileStatus().ProfileChecks["first"].OK {
		t.Fatal("reading status mutated the previous probe")
	}
}
