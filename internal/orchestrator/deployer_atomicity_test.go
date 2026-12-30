package orchestrator

import (
	"testing"

	"github.com/asdl/hub/internal/models"
	"github.com/asdl/hub/internal/testutil"
)

func TestDispatchRollsBackAllJobsOnFailure(t *testing.T) {
	for _, tc := range []struct{ name, trigger string }{
		{"deployment insert", "CREATE TRIGGER reject_deployment BEFORE INSERT ON deployments BEGIN SELECT RAISE(ABORT, 'reject deployment'); END"},
		{"project update", "CREATE TRIGGER reject_project_update BEFORE UPDATE ON projects BEGIN SELECT RAISE(ABORT, 'reject update'); END"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := testutil.NewDB(t, &models.Node{}, &models.Job{}, &models.Project{}, &models.ProjectPlugin{}, &models.Deployment{}, &models.GitHubToken{})
			old := models.Node{ID: "old", Hostname: "old", VPNIP: "10.0.0.1", Online: true}
			target := models.Node{ID: "new", Hostname: "new", VPNIP: "10.0.0.2", Online: true}
			project := models.Project{ID: "p1", Name: "chat", NodeID: old.ID, Image: "old:v1", DeploymentID: "previous"}
			plugin := models.ProjectPlugin{ID: "pp1", ProjectID: project.ID, PluginID: "redis", Vars: models.SecretEnvVars{
				{Key: "password", Value: "pw"}, {Key: PersistVarKey, Value: "on"}, {Key: SnapshotVarKey, Value: "on"},
			}}
			for _, item := range []any{&old, &target, &project, &plugin} {
				if err := db.Create(item).Error; err != nil {
					t.Fatal(err)
				}
			}
			SetSnapshotHub("secret", "https://example.invalid", 0, 0)
			t.Cleanup(func() { SetSnapshotHub("", "", 0, 0) })
			if err := db.Exec(tc.trigger).Error; err != nil {
				t.Fatal(err)
			}
			job, deployment, err := NewDeployer(db).Dispatch(&project, &target, "image:v2", DeployMeta{Trigger: TriggerMigration})
			if err == nil || job != nil || deployment != nil {
				t.Fatalf("Dispatch = %v, %v, %v; want error and no results", job, deployment, err)
			}
			for _, model := range []any{&models.Job{}, &models.Deployment{}} {
				var count int64
				if err := db.Model(model).Count(&count).Error; err != nil {
					t.Fatal(err)
				}
				if count != 0 {
					t.Errorf("%T count = %d after rollback", model, count)
				}
			}
			var saved models.Project
			if err := db.First(&saved, "id = ?", project.ID).Error; err != nil {
				t.Fatal(err)
			}
			if saved.DeploymentID != "previous" || project.DeploymentID != "previous" {
				t.Errorf("deployment IDs after rollback: stored %q, in-memory %q", saved.DeploymentID, project.DeploymentID)
			}
		})
	}
}
