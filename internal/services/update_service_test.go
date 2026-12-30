package services

import (
	"net/http"
	"strings"
	"testing"

	"github.com/asdl/hub/internal/testutil"
)

func TestNewerVersion(t *testing.T) {
	cases := []struct {
		a, b string
		want bool
	}{
		{"v0.6.2", "v0.6.1", true},
		{"v0.10.0", "v0.9.9", true},
		{"v1.0.0", "v0.99.99", true},
		{"v0.6.1", "v0.6.1", false},
		{"v0.6.0", "v0.6.1", false},
		{"v0.6.2", "dev", false},
		{"", "v0.6.1", false},
		{"v0.6.2-rc1", "v0.6.1", false},
	}
	for _, tc := range cases {
		if got := newerVersion(tc.a, tc.b); got != tc.want {
			t.Errorf("newerVersion(%q, %q) = %v, want %v", tc.a, tc.b, got, tc.want)
		}
	}
}

func TestUpdate_WaitsForJobsThenUpgrades(t *testing.T) {
	inFlight := 2
	defer func(f func() bool) { canSelfUpdate = f }(canSelfUpdate)
	canSelfUpdate = func() bool { return true }
	s := NewUpdateService("v1.0.0")
	s.latest = "v1.1.0"
	s.SetInFlightJobs(func() int { return inFlight })

	c, w := testutil.NewContext(http.MethodPost, "/system/update", "")
	s.Update(c)
	if w.Code != http.StatusAccepted || !strings.Contains(w.Body.String(), `"waiting_for_jobs":2`) {
		t.Fatalf("update with jobs running answered %d %s, want 202 waiting for 2", w.Code, w.Body.String())
	}
	s.mu.RLock()
	waiting := s.waitingFor
	s.mu.RUnlock()
	if waiting != 2 {
		t.Errorf("waitingFor = %d, want 2", waiting)
	}
}
