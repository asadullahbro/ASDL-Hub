package orchestrator

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/asdl/hub/internal/nodes"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/asdl/hub/internal/models"
	"github.com/asdl/hub/internal/testutil"
)

// archEnv: p1 "api" runs on "dead" (amd64, offline); "arm" (arm64, healthiest) and "x86" (amd64) are online.
func archEnv(t *testing.T) (*HealthService, *JobService, *gorm.DB) {
	hs, js, db := newFailoverEnv(t)
	db.Model(&models.Node{}).Where("id = ?", "dead").Update("architecture", "amd64")
	db.Model(&models.Node{}).Where("id = ?", "good").Updates(map[string]interface{}{"id": "arm", "architecture": "arm64", "hostname": "arm"})
	db.Model(&models.Node{}).Where("id = ?", "ok").Updates(map[string]interface{}{"id": "x86", "architecture": "amd64", "hostname": "x86"})
	return hs, js, db
}

func setPlatforms(db *gorm.DB, emulate bool, platforms ...string) {
	db.Model(&models.Project{}).Where("id = ?", "p1").Select("platforms", "emulate").
		Updates(&models.Project{Platforms: platforms, Emulate: emulate})
}

func candidateIDs(db *gorm.DB) []string {
	p := loadProject(db)
	var ids []string
	for _, c := range rankPlacements(placementCandidates(db, &p, nil, time.Now())) {
		ids = append(ids, c.Node.ID)
	}
	return ids
}

func TestPlacement_SkipsNodesTheImageDoesNotSupport(t *testing.T) {
	_, _, db := archEnv(t)
	setPlatforms(db, false, "linux/amd64")
	if got := candidateIDs(db); strings.Join(got, ",") != "x86" {
		t.Errorf("candidates for an amd64-only image = %v, want only x86", got)
	}
	setPlatforms(db, false, "linux/arm64")
	if got := candidateIDs(db); strings.Join(got, ",") != "arm" {
		t.Errorf("candidates for an arm64-only image = %v, want only arm", got)
	}
	setPlatforms(db, false, "linux/amd64", "linux/arm64")
	if got := candidateIDs(db); len(got) != 2 {
		t.Errorf("a multi-arch image should fit both nodes, got %v", got)
	}
}

func TestPlacement_UnknownPlatformsAllowEveryNode(t *testing.T) {
	_, _, db := archEnv(t)
	if got := candidateIDs(db); len(got) != 2 {
		t.Errorf("unknown platforms must allow all nodes, got %v", got)
	}
}

func TestPlacement_EmulationAllowsAnyNodeButPrefersNative(t *testing.T) {
	_, _, db := archEnv(t)
	// "arm" is the healthier node, but the image is amd64.
	setPlatforms(db, true, "linux/amd64")
	got := candidateIDs(db)
	if strings.Join(got, ",") != "x86,arm" {
		t.Errorf("with emulation the native node should come first and the other stay possible, got %v", got)
	}
}

func TestFailover_GoesToACompatibleNode(t *testing.T) {
	hs, _, db := archEnv(t)
	setPlatforms(db, false, "linux/amd64")
	p := loadProject(db)
	hs.handleUnhealthyProject(&p)
	var job models.Job
	if err := db.First(&job, "type = ?", models.JobTypeDeploy).Error; err != nil || job.NodeID != "x86" {
		t.Errorf("failover job = %+v (%v), want node x86", job, err)
	}
}

func TestDeploy_PayloadAllowsEmulationOnlyWhenOn(t *testing.T) {
	_, _, db := archEnv(t)
	p := loadProject(db)
	var arm models.Node
	db.First(&arm, "id = ?", "arm")
	job, _, err := NewDeployer(db).Dispatch(&p, &arm, p.Image, DeployMeta{Trigger: TriggerManual})
	if err != nil || job.Payload != nil || strings.Contains(strings.Join(job.Environment, "\n"), AllowEmulationEnv) {
		t.Fatalf("emulate off: job payload %+v env %v, err %v", job.Payload, job.Environment, err)
	}
	p.Emulate = true
	job, _, _ = NewDeployer(db).Dispatch(&p, &arm, p.Image, DeployMeta{Trigger: TriggerManual})
	if job.Payload == nil || !job.Payload.AllowEmulation {
		t.Errorf("emulate on: payload %+v, want allow_emulation", job.Payload)
	}
	if !strings.Contains(strings.Join(job.Environment, "\n"), "ASDL_ALLOW_EMULATION=true") {
		t.Errorf("emulate on: env %v, want ASDL_ALLOW_EMULATION=true", job.Environment)
	}
}

// failDeploy queues a deploy of p1 on node and reports it failed with the given result body.
func failDeploy(t *testing.T, db *gorm.DB, js *JobService, node, vpn, body string) {
	t.Helper()
	p := loadProject(db)
	var n models.Node
	db.First(&n, "id = ?", node)
	job, _, err := NewDeployer(db).Dispatch(&p, &n, p.Image, DeployMeta{Trigger: TriggerManual})
	if err != nil {
		t.Fatal(err)
	}
	c, w := testutil.NewContext(http.MethodPost, "/jobs/x/complete", body)
	c.Params = gin.Params{{Key: "id", Value: job.ID}}
	c.Set("vpn_ip", vpn)
	js.Complete(c)
	if w.Code != http.StatusOK {
		t.Fatalf("complete: %d %s", w.Code, w.Body.String())
	}
}

func pendingDeploys(db *gorm.DB) []models.Job {
	var jobs []models.Job
	db.Where("type = ? AND status = ?", models.JobTypeDeploy, models.JobStatusPending).Find(&jobs)
	return jobs
}

func TestArchMismatch_RecordsPlatformsAndRetriesOnCompatibleNode(t *testing.T) {
	_, js, db := archEnv(t)
	db.Model(&models.Project{}).Where("id = ?", "p1").Update("node_id", "")
	failDeploy(t, db, js, "arm", "10.0.0.3",
		`{"status":"failed","logs":"exec format error","error_code":"arch_mismatch","image_platforms":["linux/amd64","unknown/unknown"]}`)

	p := loadProject(db)
	if len(p.Platforms) != 1 || p.Platforms[0] != "linux/amd64" {
		t.Errorf("platforms = %v, want [linux/amd64]", p.Platforms)
	}
	jobs := pendingDeploys(db)
	if len(jobs) != 1 || jobs[0].NodeID != "x86" {
		t.Fatalf("retry jobs = %+v, want one on x86", jobs)
	}
	if p.Status != "deploying" {
		t.Errorf("status = %q, want deploying while the retry runs", p.Status)
	}
}

func TestArchMismatch_WithoutPlatformsMarksNodeIncompatible(t *testing.T) {
	_, js, db := archEnv(t)
	db.Model(&models.Project{}).Where("id = ?", "p1").Update("node_id", "")
	failDeploy(t, db, js, "arm", "10.0.0.3", `{"status":"failed","error_code":"arch_mismatch"}`)
	p := loadProject(db)
	if len(p.IncompatibleNodes) != 1 || p.IncompatibleNodes[0] != "arm" {
		t.Errorf("incompatible nodes = %v, want [arm]", p.IncompatibleNodes)
	}
	if jobs := pendingDeploys(db); len(jobs) != 1 || jobs[0].NodeID != "x86" {
		t.Errorf("retry jobs = %+v, want one on x86", jobs)
	}
}

func TestArchMismatch_NoCompatibleNodeFailsWithClearMessage(t *testing.T) {
	_, js, db := archEnv(t)
	db.Model(&models.Project{}).Where("id = ?", "p1").Update("node_id", "")
	db.Model(&models.Node{}).Where("id = ?", "x86").Update("online", false)
	failDeploy(t, db, js, "arm", "10.0.0.3",
		`{"status":"failed","error_code":"arch_mismatch","image_platforms":["linux/amd64"]}`)
	if jobs := pendingDeploys(db); len(jobs) != 0 {
		t.Errorf("nothing can run it, yet %d deploys were queued", len(jobs))
	}
	if p := loadProject(db); p.Status != "failed" {
		t.Errorf("status = %q, want failed", p.Status)
	}
	if got := NoCompatibleNodeMessage(&models.Project{Platforms: []string{"linux/amd64"}}); got != "image is linux/amd64 only; no amd64 node online" {
		t.Errorf("message = %q", got)
	}
}

func TestSuccessfulDeployLearnsPlatforms(t *testing.T) {
	_, js, db := archEnv(t)
	failDeploy(t, db, js, "x86", "10.0.0.4", `{"status":"completed","image_platforms":["linux/amd64","linux/arm64"],"image_arch":"amd64"}`)
	if p := loadProject(db); len(p.Platforms) != 2 {
		t.Errorf("platforms = %v, want both", p.Platforms)
	}
}

func TestMove_RefusedToIncompatibleNodeUnlessEmulating(t *testing.T) {
	hs, js, db := archEnv(t)
	_ = hs
	db.Model(&models.Project{}).Where("id = ?", "p1").Update("node_id", "x86")
	setPlatforms(db, false, "linux/amd64")
	ms := NewMigrationService(db, js, nil, NewDeployer(db))
	move := func() (int, string) {
		c, w := testutil.NewContext(http.MethodPost, "/migrations", `{"project_id":"p1","target_node_id":"arm"}`)
		ms.MigrateProject(c)
		return w.Code, w.Body.String()
	}
	if code, body := move(); code != http.StatusConflict || !strings.Contains(body, "emulate=true") {
		t.Fatalf("move to arm: %d %s, want a refusal that mentions emulate", code, body)
	}
	if len(pendingDeploys(db)) != 0 {
		t.Error("a refused move must not queue a deploy")
	}
	setPlatforms(db, true, "linux/amd64")
	if code, body := move(); code != http.StatusAccepted {
		t.Fatalf("move with emulation: %d %s", code, body)
	}
}

// Failover and moves go through the same dispatch, so an emulating app carries the variable there too.
func TestFailover_PassesAllowEmulationWhenOn(t *testing.T) {
	hs, _, db := archEnv(t)
	setPlatforms(db, true, "linux/amd64")
	p := loadProject(db)
	hs.handleUnhealthyProject(&p)
	var job models.Job
	if err := db.First(&job, "type = ?", models.JobTypeDeploy).Error; err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(job.Environment, "\n"), "ASDL_ALLOW_EMULATION=true") {
		t.Errorf("failover env %v lacks ASDL_ALLOW_EMULATION=true", job.Environment)
	}
}

func TestHeartbeat_RecordsArchitecture(t *testing.T) {
	_, _, db := archEnv(t)
	c, w := testutil.NewContext(http.MethodPost, "/nodes/self/heartbeat", `{"architecture":"aarch64"}`)
	c.Set("vpn_ip", "10.0.0.4")
	nodes.NewNodeService(db).Heartbeat(c)
	var n models.Node
	db.First(&n, "id = ?", "x86")
	if w.Code != http.StatusOK || n.Architecture != "arm64" {
		t.Errorf("heartbeat %d, architecture %q, want arm64", w.Code, n.Architecture)
	}
}
