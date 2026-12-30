package orchestrator

import (
	"fmt"
	"testing"

	"github.com/asdl/hub/internal/models"
	"github.com/asdl/hub/internal/testutil"
)

func TestRank_BalancedPrefersLessLoadedOverMasterAndHealth(t *testing.T) {
	a, b := cand("big", 60, 99, 0), cand("small", 95, 99, 0)
	a.Balanced, b.Balanced = true, true
	a.Load, b.Load = 0.5, 1.0
	b.IsMaster = true
	sameOrder(t, rankPlacements([]placementCandidate{b, a}), "big", "small")
}

func TestPlanRebalance_SpreadsByRAMAndSkipsPinned(t *testing.T) {
	db := testutil.NewDB(t, &models.Node{}, &models.Project{}, &models.Migration{}, &models.Setting{})
	db.Create(&models.Node{ID: "big", Hostname: "big", VPNIP: "10.0.0.1", Online: true, MemoryTotal: 16 << 30})
	db.Create(&models.Node{ID: "small", Hostname: "small", VPNIP: "10.0.0.2", Online: true, MemoryTotal: 4 << 30})
	for i := 0; i < 10; i++ {
		db.Create(&models.Project{ID: fmt.Sprintf("p%d", i), Name: fmt.Sprintf("app%d", i), NodeID: "small", Image: "img", AutoPort: true, Pinned: i == 0})
	}
	moves, bal := planRebalance(db)
	if len(moves) == 0 {
		t.Fatal("expected moves off the small node")
	}
	for _, m := range moves {
		if m.ProjectID == "p0" || m.ToID != "big" {
			t.Fatalf("bad move %+v", m)
		}
	}
	// 10 apps over 20 GB: the big node should end with about 4x the apps of the small one.
	got := map[string]int{}
	for _, b := range bal {
		got[b.NodeID] = b.Apps
	}
	if got["big"] < 6 || got["small"] > 4 {
		t.Fatalf("not spread by RAM: %v", got)
	}
}
