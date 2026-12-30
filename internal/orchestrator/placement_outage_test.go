package orchestrator

import (
	"testing"
	"time"

	"github.com/asdl/hub/internal/models"
	"github.com/asdl/hub/internal/testutil"
)

// Planned outages don't lower a node's placement score the way real drop-outs do.
func TestPlacement_PlannedOutageDoesNotCountAgainstTheNode(t *testing.T) {
	db := testutil.NewDB(t, &models.Node{}, &models.NodeOutage{}, &models.Project{}, &models.Setting{})
	db.Create(&models.Node{ID: "n1", Hostname: "laptop", VPNIP: "10.100.0.2", Online: true, LastHeartbeat: time.Now(), HealthScore: 80})
	db.Create(&models.Node{ID: "n2", Hostname: "pc", VPNIP: "10.100.0.3", Online: true, LastHeartbeat: time.Now(), HealthScore: 80})
	db.Create(&models.NodeOutage{NodeID: "n1", StartedAt: time.Now().Add(-2 * time.Minute), Planned: true})

	// A real drop-out on the other node is not planned, and only it is held against its node.
	db.Create(&models.NodeOutage{NodeID: "n2", StartedAt: time.Now().Add(-time.Hour)})
	cands := placementCandidates(db, &models.Project{ID: "p", NodeID: "elsewhere"}, nil, time.Now())
	for _, c := range cands {
		if c.Node.ID == "n2" && c.OutagesToday != 1 {
			t.Errorf("pc's unplanned outage counted %d times, want 1", c.OutagesToday)
		}
	}
	for _, c := range placementCandidates(db, &models.Project{ID: "p", NodeID: "elsewhere"}, nil, time.Now()) {
		if c.Node.ID == "n1" && c.OutagesToday != 0 {
			t.Errorf("laptop's planned outage counted against it (%d)", c.OutagesToday)
		}
	}
}
