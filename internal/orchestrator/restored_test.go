package orchestrator

import (
	"testing"
	"time"

	"github.com/asdl/hub/internal/hubbackup"
	"github.com/asdl/hub/internal/models"
	"github.com/asdl/hub/internal/testutil"
)

// After a restore, nodes that haven't found the Hub yet look dead. Their apps still run, so they must not be moved.
func TestRestoredHubLeavesAppsOfSilentNodesAlone(t *testing.T) {
	db := testutil.NewDB(t, &models.Node{}, &models.Project{}, &models.Migration{}, &models.Job{}, &models.Deployment{}, &models.Setting{}, &models.Move{}, &models.AppOutage{},
		&models.ProjectPlugin{}, &models.Container{}, &models.NodeOutage{}, &models.PluginSnapshot{})
	now := time.Now()
	db.Create(&models.Node{ID: "silent", Hostname: "silent", VPNIP: "10.0.0.2", LastHeartbeat: now.Add(-9 * time.Hour)})
	db.Create(&models.Node{ID: "back", Hostname: "back", VPNIP: "10.0.0.3", Online: true, HealthScore: 90, LastHeartbeat: now})
	app := &models.Project{ID: "app", Name: "app", NodeID: "silent", Image: "img", Status: "running"}
	db.Create(app)
	db.Create(&models.Setting{Key: hubbackup.RestoredAtKey, Value: now.Add(-time.Hour).UTC().Format(time.RFC3339)})
	s := NewHealthService(db, nil, nil, NewDeployer(db))
	count := func() (n int64) { db.Model(&models.Job{}).Count(&n); return }

	s.handleUnhealthyProject(app)
	if count() != 0 {
		t.Fatal("the app was started a second time")
	}
	// Once the node has reported and then really goes down, failover works as always.
	db.Model(&models.Node{}).Where("id = ?", "silent").Update("last_heartbeat", now.Add(-10*time.Minute))
	s.handleUnhealthyProject(app)
	if count() != 1 {
		t.Fatalf("%d jobs after the node was back and went down", count())
	}
}
