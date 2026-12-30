package services

import (
	"net/http"
	"testing"
	"time"

	"github.com/asdl/hub/internal/models"
	"github.com/asdl/hub/internal/testutil"
)

// An agent that says it is going away (someone stopped it) leaves a planned outage behind.
func TestPlannedOutage_IsRecordedAsPlanned(t *testing.T) {
	db := testutil.NewDB(t, &models.Node{}, &models.NodeOutage{}, &models.Setting{})
	svc := NewNodeService(db)
	last := time.Now().Add(-2 * time.Minute)
	db.Create(&models.Node{ID: "n1", Hostname: "laptop", VPNIP: "10.100.0.2", Online: true, LastHeartbeat: last, HealthScore: 80})

	c, w := testutil.NewContext(http.MethodPost, "/nodes/self/going-away", "")
	c.Set("vpn_ip", "10.100.0.2")
	svc.GoingAway(c)
	if w.Code != http.StatusOK {
		t.Fatalf("going-away answered %d", w.Code)
	}
	// The agent said goodbye seconds after its last heartbeat.
	db.Model(&models.Node{}).Where("id = ?", "n1").Update("going_away_at", last.Add(5*time.Second))

	svc.sweepOffline(time.Now(), time.Now().Add(-time.Hour))
	var o models.NodeOutage
	if err := db.First(&o, "node_id = ?", "n1").Error; err != nil || !o.Planned {
		t.Fatalf("outage after going away: %+v (%v), want planned", o, err)
	}
}

// A goodbye long before the node went quiet (an agent that said it was stopping but kept running) doesn't make
// a later, real outage planned.
func TestPlannedOutage_StaleGoodbyeIgnored(t *testing.T) {
	long := time.Now().Add(-3 * time.Hour)
	n := &models.Node{LastHeartbeat: time.Now().Add(-2 * time.Minute), GoingAwayAt: &long}
	if wentAwayOnPurpose(n) {
		t.Error("a goodbye from hours before counted")
	}
	soon := n.LastHeartbeat.Add(3 * time.Second)
	n.GoingAwayAt = &soon
	if !wentAwayOnPurpose(n) {
		t.Error("a goodbye right after the last heartbeat didn't count")
	}
}
