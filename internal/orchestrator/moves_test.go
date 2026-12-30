package orchestrator

import (
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/asdl/hub/internal/models"
	"github.com/asdl/hub/internal/testutil"
)

// moveEnv is a project p1 on node "good" with two plugins that keep snapshots (redis and a custom "kv"), a
// second node "other" to move it to, and the real job service and move routes on one database.
type moveEnv struct {
	*snapEnv
	js *JobService
	d  *Deployer
}

func newMoveEnv(t *testing.T) *moveEnv {
	t.Helper()
	e := newSnapEnv(t)
	if err := saveCustomPlugins(e.db, []PluginManifest{{
		ID: "kv", Name: "KV", Image: "kv:1", Port: 7000, Command: []string{"kv"},
		Persist: &PluginPersist{DataPath: "/data", Command: []string{"kv", "--dir", "/data"}},
	}}); err != nil {
		t.Fatal(err)
	}
	e.db.Create(&models.ProjectPlugin{ID: "pp2", ProjectID: "p1", PluginID: "kv", Vars: models.SecretEnvVars{
		{Key: PersistVarKey, Value: "on"}, {Key: SnapshotVarKey, Value: "on"}}})
	return &moveEnv{snapEnv: e, js: NewJobService(e.db), d: NewDeployer(e.db)}
}

var nodeIPs = map[string]string{"good": "10.0.0.3", "other": "10.0.0.4"}

// start dispatches a planned move good -> other and returns the move.
func (e *moveEnv) start() *models.Move {
	e.t.Helper()
	var target models.Node
	e.db.First(&target, "id = ?", "other")
	e.db.First(&e.project, "id = ?", "p1")
	if _, _, err := e.d.Dispatch(&e.project, &target, "img:v2", DeployMeta{Trigger: TriggerMigration}); err != nil {
		e.t.Fatal(err)
	}
	return e.move()
}

func (e *moveEnv) move() *models.Move {
	e.t.Helper()
	var mv models.Move
	if err := e.db.Order("created_at desc").First(&mv, "project_id = ?", "p1").Error; err != nil {
		e.t.Fatal(err)
	}
	return &mv
}

func (e *moveEnv) project1() models.Project {
	var p models.Project
	e.db.First(&p, "id = ?", "p1")
	return p
}

// report delivers a node's report for a job through the real Complete handler.
func (e *moveEnv) report(jobID, status string) {
	e.t.Helper()
	var job models.Job
	if err := e.db.First(&job, "id = ?", jobID).Error; err != nil {
		e.t.Fatal(err)
	}
	c, w := testutil.NewContext(http.MethodPost, "/jobs/"+jobID+"/complete", `{"status":"`+status+`","logs":"x"}`)
	c.Params = gin.Params{{Key: "id", Value: jobID}}
	c.Set("vpn_ip", nodeIPs[job.NodeID])
	e.js.Complete(c)
	if w.Code != http.StatusOK {
		e.t.Fatalf("complete %s: %d %s", jobID, w.Code, w.Body.String())
	}
}

func (e *moveEnv) setStatus(jobID, status string) {
	e.t.Helper()
	now := time.Now()
	e.db.Model(&models.Job{}).Where("id = ?", jobID).Updates(map[string]interface{}{"status": status, "started_at": now})
}

func (e *moveEnv) jobs(op string) []models.Job {
	var all, out []models.Job
	e.db.Order("created_at asc").Find(&all)
	for _, j := range all {
		if j.Payload != nil && j.Payload.Operation == op {
			out = append(out, j)
		}
	}
	return out
}

func (e *moveEnv) phase() string { return e.move().Phase }

func (e *moveEnv) resumeOK(mv *models.Move, node string) int {
	e.t.Helper()
	*e.caller = nodeIPs[node]
	defer func() { *e.caller = "10.0.0.3" }()
	code, _, _ := e.do("GET", "/api/v1/moves/"+mv.ID+"/resume-ok", MoveToken("hub-secret", mv.ID), nil)
	return code
}

func (e *moveEnv) assertOnlyOne(want string) {
	e.t.Helper()
	if p := e.project1(); p.NodeID != want {
		e.t.Fatalf("project is recorded on %q, want %q", p.NodeID, want)
	}
}

// ---- the move succeeds ----

func TestMove_SuccessWithTwoPluginsCommitsAndRemovesTheSource(t *testing.T) {
	e := newMoveEnv(t)
	mv := e.start()
	snaps := snapshotJobIDs(mv)
	if len(snaps) != 2 {
		t.Fatalf("want one final snapshot per plugin, got %v", snaps)
	}
	for _, id := range snaps {
		var j models.Job
		e.db.First(&j, "id = ?", id)
		if j.NodeID != "good" || j.Scope != models.AppScope("p1") {
			t.Errorf("snapshot job %s on %s scope %q; want the source, scoped to the project", id, j.NodeID, j.Scope)
		}
		e.report(id, models.JobStatusCompleted)
	}
	e.report(mv.DeployJobID, models.JobStatusCompleted)

	if got := e.phase(); got != models.MovePhaseCommitted {
		t.Fatalf("phase = %s, want committed", got)
	}
	e.assertOnlyOne("other")
	if n := len(e.jobs(moveFenceOp)) + len(e.jobs(moveResumeOp)); n != 0 {
		t.Errorf("a successful move queued %d fence/resume jobs", n)
	}
	var stop models.Job
	if err := e.db.First(&stop, "node_id = ? AND type = ?", "good", models.JobTypeFailoverStop).Error; err != nil {
		t.Errorf("the source copy must be removed after the move: %v", err)
	}
}

// ---- destination failure ----

func TestMove_DestinationFailureKeepsSourceStoppedUntilTheDestinationIsFenced(t *testing.T) {
	e := newMoveEnv(t)
	mv := e.start()
	for _, id := range snapshotJobIDs(mv) {
		e.report(id, models.JobStatusCompleted)
	}
	e.setStatus(mv.DeployJobID, models.JobStatusRunning)
	e.report(mv.DeployJobID, models.JobStatusFailed)

	if got := e.phase(); got != models.MovePhaseRollingBack {
		t.Fatalf("phase = %s, want rolling_back", got)
	}
	e.assertOnlyOne("good")
	fences := e.jobs(moveFenceOp)
	if len(fences) != 1 || fences[0].NodeID != "other" {
		t.Fatalf("want one fence job on the destination, got %+v", fences)
	}
	if !strings.Contains(fences[0].Command, "docker rm -f 'chat'") || !strings.Contains(fences[0].Command, "still present") {
		t.Errorf("the fence must remove the project and fail if anything is left:\n%s", fences[0].Command)
	}
	if n := len(e.jobs(moveResumeOp)); n != 0 {
		t.Fatalf("the source was resumed before the destination was fenced (%d resume jobs)", n)
	}
	if code := e.resumeOK(e.move(), "good"); code != http.StatusConflict {
		t.Errorf("resume-ok before the fence: %d, want 409", code)
	}

	e.report(fences[0].ID, models.JobStatusCompleted)
	if got := e.phase(); got != models.MovePhaseResuming {
		t.Fatalf("phase = %s after the fence, want resuming", got)
	}
	resume := e.jobs(moveResumeOp)
	if len(resume) != 1 || resume[0].NodeID != "good" {
		t.Fatalf("want one resume job on the source, got %+v", resume)
	}
	if code := e.resumeOK(e.move(), "other"); code != http.StatusConflict {
		t.Errorf("resume-ok asked from the destination: %d, want 409", code)
	}
	if code := e.resumeOK(e.move(), "good"); code != http.StatusOK {
		t.Errorf("resume-ok from the source after the fence: %d, want 200", code)
	}
	e.report(resume[0].ID, models.JobStatusCompleted)
	if got := e.phase(); got != models.MovePhaseRecovered {
		t.Fatalf("phase = %s, want recovered", got)
	}
	e.assertOnlyOne("good")
	if p := e.project1(); p.Status != "running" {
		t.Errorf("project status %q, want running", p.Status)
	}
	if code := e.resumeOK(e.move(), "good"); code != http.StatusConflict {
		t.Errorf("a resume job that runs again after recovery must be refused: %d", code)
	}
}

func TestMove_FenceThatFailsIsQueuedAgainAndNeverSkipped(t *testing.T) {
	e := newMoveEnv(t)
	mv := e.start()
	for _, id := range snapshotJobIDs(mv) {
		e.report(id, models.JobStatusCompleted)
	}
	e.report(mv.DeployJobID, models.JobStatusFailed)
	first := e.jobs(moveFenceOp)[0]
	e.report(first.ID, models.JobStatusFailed)
	if n := len(e.jobs(moveResumeOp)); n != 0 {
		t.Fatalf("a failed fence must not allow the source to start (%d resume jobs)", n)
	}
	// the minute-by-minute pass queues another one, and does so once, not on every pass
	e.js.moves.reconcileAll(time.Now())
	e.js.moves.reconcileAll(time.Now())
	if n := len(e.jobs(moveFenceOp)); n != 2 {
		t.Fatalf("want exactly one retry of the fence, have %d fence jobs", n)
	}
	for i := 0; i < 10; i++ {
		for _, f := range e.jobs(moveFenceOp) {
			if f.Status == models.JobStatusPending {
				e.report(f.ID, models.JobStatusFailed)
			}
		}
		e.js.moves.reconcileAll(time.Now())
	}
	if n := len(e.jobs(moveFenceOp)); n != moveMaxAttempts {
		t.Errorf("fence attempts = %d, want the cap of %d", n, moveMaxAttempts)
	}
	if n := len(e.jobs(moveResumeOp)); n != 0 || e.phase() != models.MovePhaseRollingBack {
		t.Errorf("an unfenced destination must keep the source stopped (resume jobs %d, phase %s)", n, e.phase())
	}
}

// ---- ambiguous timeout and late completions ----

func TestMove_TimeoutWhileTheDeployMayStillBeRunningFencesBehindIt(t *testing.T) {
	e := newMoveEnv(t)
	mv := e.start()
	for _, id := range snapshotJobIDs(mv) {
		e.report(id, models.JobStatusCompleted)
	}
	e.setStatus(mv.DeployJobID, models.JobStatusRunning) // the destination took it; we never hear back
	e.db.Model(&models.Move{}).Where("id = ?", mv.ID).Update("created_at", time.Now().Add(-moveDeadline-time.Minute))
	e.js.moves.reconcileAll(time.Now())

	if got := e.phase(); got != models.MovePhaseRollingBack {
		t.Fatalf("phase = %s, want rolling_back after the deadline", got)
	}
	if e.move().DestClean {
		t.Fatal("a deploy a node already claimed cannot count as never run")
	}
	fences := e.jobs(moveFenceOp)
	if len(fences) != 1 {
		t.Fatalf("want a fence on the destination, got %d", len(fences))
	}
	// the destination cannot start the fence while its deploy of this project is still running
	var other models.Node
	e.db.First(&other, "id = ?", "other")
	if j := e.js.nextJob(&other, time.Now()); j != nil {
		t.Fatalf("the fence started beside the running deploy: %s", j.ID)
	}
	if n := len(e.jobs(moveResumeOp)); n != 0 {
		t.Fatal("source resumed with a deploy possibly running on the destination")
	}

	// the deploy then finishes after all. It must not take the project, and the fence has to run again after it.
	e.report(mv.DeployJobID, models.JobStatusCompleted)
	e.assertOnlyOne("good")
	if got := e.phase(); got != models.MovePhaseRollingBack {
		t.Fatalf("phase = %s after the late success, want rolling_back", got)
	}
	// the earlier fence may already have run before that deploy ended, so a new one is required
	e.report(fences[0].ID, models.JobStatusCompleted)
	if got := e.phase(); got != models.MovePhaseRollingBack {
		t.Fatalf("an old fence must not release the source after a late success: phase %s", got)
	}
	fences = e.jobs(moveFenceOp)
	if len(fences) != 2 {
		t.Fatalf("want a second fence after the late success, got %d", len(fences))
	}
	if code := e.resumeOK(e.move(), "good"); code != http.StatusConflict {
		t.Errorf("resume-ok while the destination holds a copy: %d, want 409", code)
	}
	e.report(fences[1].ID, models.JobStatusCompleted)
	if got := e.phase(); got != models.MovePhaseResuming {
		t.Fatalf("phase = %s, want resuming once the second fence is done", got)
	}
}

func TestMove_LateSuccessAfterRecoveryRemovesTheDestinationCopy(t *testing.T) {
	e := newMoveEnv(t)
	mv := e.start()
	for _, id := range snapshotJobIDs(mv) {
		e.report(id, models.JobStatusCompleted)
	}
	e.report(mv.DeployJobID, models.JobStatusFailed) // e.g. marked failed by the stuck-job sweeper
	e.report(e.jobs(moveFenceOp)[0].ID, models.JobStatusCompleted)
	e.report(e.jobs(moveResumeOp)[0].ID, models.JobStatusCompleted)
	if e.phase() != models.MovePhaseRecovered {
		t.Fatalf("phase = %s, want recovered", e.phase())
	}
	// the deploy that was given up now reports success: that container exists on the destination
	e.report(mv.DeployJobID, models.JobStatusCompleted)
	e.assertOnlyOne("good")
	if n := len(e.jobs(moveFenceOp)); n != 2 {
		t.Fatalf("the stray destination copy must be fenced again, fence jobs: %d", n)
	}
	if e.phase() != models.MovePhaseRollingBack {
		t.Errorf("phase = %s, want rolling_back until the stray copy is gone", e.phase())
	}
	if p := e.project1(); p.NodeID != "good" || p.Image == "img:v2" {
		t.Errorf("the late deploy changed the project: node %s image %s", p.NodeID, p.Image)
	}
}

func TestMove_LateSnapshotUploadAndRestoreAreRefusedAfterARollback(t *testing.T) {
	e := newMoveEnv(t)
	mv := e.start()
	snap := snapshotJobIDs(mv)[0]
	body := []byte("archive")
	if code, _, _ := e.do("POST", snapPath, e.token(), body, "X-Snapshot-Trigger", "move", "X-Job-Id", snap); code != http.StatusCreated {
		t.Fatalf("upload while the move is active: %d", code)
	}
	e.report(mv.DeployJobID, models.JobStatusFailed)
	if e.phase() != models.MovePhaseRollingBack {
		t.Fatalf("phase %s", e.phase())
	}
	if code, _, _ := e.do("POST", snapPath, e.token(), body, "X-Snapshot-Trigger", "move", "X-Job-Id", snap); code != http.StatusConflict {
		t.Errorf("upload from a move snapshot after the rollback: %d, want 409", code)
	}
	if code, _, _ := e.do("GET", snapPath+"/meta?after_job="+snap, e.token(), nil); code != http.StatusConflict {
		t.Errorf("meta of an abandoned move's snapshot: %d, want 409", code)
	}
	if code, _, _ := e.do("GET", snapPath+"/latest?after_job="+snap, e.token(), nil); code != http.StatusConflict {
		t.Errorf("download of an abandoned move's snapshot: %d, want 409", code)
	}
	// ordinary snapshots keep working
	if code, _, _ := e.do("POST", snapPath, e.token(), body, "X-Snapshot-Trigger", "scheduled", "X-Job-Id", "other-job"); code != http.StatusCreated {
		t.Errorf("a scheduled upload: %d, want 201", code)
	}
}

func TestMove_ScheduledSnapshotsPauseWhileAMoveIsUnresolved(t *testing.T) {
	e := newMoveEnv(t)
	e.start()
	e.db.Where("1 = 1").Delete(&models.Job{})
	e.svc.tick(time.Now())
	var n int64
	e.db.Model(&models.Job{}).Count(&n)
	if n != 0 {
		t.Errorf("the scheduler queued %d jobs for a project that is being moved", n)
	}
}

// ---- interrupted jobs ----

func TestMove_InterruptedSecondSnapshotRollsBackAndResumesTheSource(t *testing.T) {
	e := newMoveEnv(t)
	mv := e.start()
	snaps := snapshotJobIDs(mv)
	e.report(snaps[0], models.JobStatusCompleted) // first plugin froze the source
	// the second one is interrupted: its agent restarted and never reported
	e.db.Model(&models.Job{}).Where("id = ?", snaps[1]).Updates(map[string]interface{}{
		"status": models.JobStatusRunning, "started_at": time.Now().Add(-2 * time.Hour)})
	e.js.failStuckJobs(time.Now())

	// the destination was never claimed, so the move goes straight from rolled back to resuming
	if got := e.phase(); got != models.MovePhaseResuming {
		t.Fatalf("phase = %s, want resuming after the interrupted snapshot", got)
	}
	var dep models.Job
	e.db.First(&dep, "id = ?", mv.DeployJobID)
	if dep.Status != models.JobStatusCancelled || !e.move().DestClean {
		t.Fatalf("the unclaimed destination deploy must be cancelled and counted as never run: %s clean=%v", dep.Status, e.move().DestClean)
	}
	if n := len(e.jobs(moveFenceOp)); n != 0 {
		t.Errorf("nothing ran on the destination, so there is nothing to fence (%d fence jobs)", n)
	}
	resume := e.jobs(moveResumeOp)
	if len(resume) != 1 || resume[0].NodeID != "good" || e.phase() != models.MovePhaseResuming {
		t.Fatalf("the source must be resumed: %+v (phase %s)", resume, e.phase())
	}
	if !strings.Contains(resume[0].Command, "docker start 'chat'") || !strings.Contains(resume[0].Command, "asdl.companion-of=p1") {
		t.Errorf("resume must start the plugins and the app:\n%s", resume[0].Command)
	}
	if code := e.resumeOK(e.move(), "good"); code != http.StatusOK {
		t.Errorf("resume-ok: %d, want 200", code)
	}
	// the interrupted job's snapshot would be of a running source now; its late upload is refused
	if code, _, _ := e.do("POST", snapPath, e.token(), []byte("late"), "X-Snapshot-Trigger", "move", "X-Job-Id", snaps[1]); code != http.StatusConflict {
		t.Errorf("late upload from the interrupted snapshot: %d, want 409", code)
	}
	// and so is its late 'completed' report changing anything
	e.report(snaps[1], models.JobStatusCompleted)
	if e.phase() != models.MovePhaseResuming {
		t.Errorf("a late report moved the move to %s", e.phase())
	}
	e.report(resume[0].ID, models.JobStatusCompleted)
	if e.phase() != models.MovePhaseRecovered {
		t.Errorf("phase = %s, want recovered", e.phase())
	}
}

func TestMove_ResumeThatFailsIsQueuedAgain(t *testing.T) {
	e := newMoveEnv(t)
	mv := e.start()
	e.report(snapshotJobIDs(mv)[0], models.JobStatusFailed)
	resume := e.jobs(moveResumeOp)
	if len(resume) != 1 {
		t.Fatalf("want a resume job, got %d", len(resume))
	}
	e.report(resume[0].ID, models.JobStatusFailed)
	if n := len(e.jobs(moveResumeOp)); n != 2 {
		t.Fatalf("a failed resume must be retried, have %d resume jobs", n)
	}
	e.js.reconcileMovesNow()
	if n := len(e.jobs(moveResumeOp)); n != 2 {
		t.Fatalf("reconcile must not duplicate a resume that is already queued, have %d", n)
	}
}

func TestMove_ResumeJobThatRunsLateStartsNothingWhenANewMoveBegan(t *testing.T) {
	e := newMoveEnv(t)
	mv := e.start()
	e.report(snapshotJobIDs(mv)[0], models.JobStatusFailed)
	if e.phase() != models.MovePhaseResuming {
		t.Fatalf("phase %s", e.phase())
	}
	old := e.move()
	// the source was offline, so the resume job has not run. Meanwhile a person redeploys by hand.
	var source models.Node
	e.db.First(&source, "id = ?", "good")
	e.db.First(&e.project, "id = ?", "p1")
	if _, _, err := e.d.Dispatch(&e.project, &source, "img:v3", DeployMeta{Trigger: TriggerManual}); err != nil {
		t.Fatal(err)
	}
	if got := e.phase(); got != models.MovePhaseSuperseded {
		t.Fatalf("phase = %s, want superseded", got)
	}
	if code := e.resumeOK(old, "good"); code != http.StatusConflict {
		t.Errorf("the stale resume job was allowed to start the source: %d", code)
	}
}

// ---- guards ----

func TestMove_AutomaticDeploysWaitWhileAMoveIsUnresolved(t *testing.T) {
	e := newMoveEnv(t)
	e.start()
	var good, other models.Node
	e.db.First(&good, "id = ?", "good")
	e.db.First(&other, "id = ?", "other")
	e.db.First(&e.project, "id = ?", "p1")
	for _, trig := range []string{TriggerCI, TriggerFailover, TriggerMigration, TriggerRollback} {
		before := e.countJobs()
		if _, _, err := e.d.Dispatch(&e.project, &good, "img:v3", DeployMeta{Trigger: trig}); err == nil {
			t.Errorf("%s deploy started while a move was unresolved", trig)
		}
		if e.countJobs() != before {
			t.Errorf("%s deploy queued jobs even though it was refused", trig)
		}
	}
	h := &HealthService{db: e.db}
	if !h.plannedMoveInProgress(&e.project) {
		t.Error("health checks must not treat the frozen source as a crash")
	}
	// An offline source cannot finish or undo the move: failover is allowed, and ends it.
	e.db.Model(&models.Node{}).Where("id = ?", "good").Update("online", false)
	e.db.Model(&models.Deployment{}).Where("1 = 1").Update("status", models.DeploymentStatusFailed) // the destination's deploy gave up
	if h.plannedMoveInProgress(&e.project) {
		t.Error("with the source offline the usual failover must apply")
	}
	if _, _, err := e.d.Dispatch(&e.project, &other, "img:v2", DeployMeta{Trigger: TriggerFailover}); err != nil {
		t.Fatalf("failover from an offline source must be allowed: %v", err)
	}
	if e.phase() != models.MovePhaseSuperseded {
		t.Errorf("phase = %s, want superseded", e.phase())
	}
}

func (e *moveEnv) countJobs() int64 {
	var n int64
	e.db.Model(&models.Job{}).Count(&n)
	return n
}

func TestMove_ManualRedeployTakesOverAndFencesTheDestination(t *testing.T) {
	e := newMoveEnv(t)
	mv := e.start()
	e.setStatus(mv.DeployJobID, models.JobStatusRunning)
	var good models.Node
	e.db.First(&good, "id = ?", "good")
	e.db.First(&e.project, "id = ?", "p1")
	if _, _, err := e.d.Dispatch(&e.project, &good, "img:v3", DeployMeta{Trigger: TriggerManual}); err != nil {
		t.Fatal(err)
	}
	if e.phase() != models.MovePhaseSuperseded {
		t.Fatalf("phase %s", e.phase())
	}
	if fences := e.jobs(moveFenceOp); len(fences) != 1 || fences[0].NodeID != "other" {
		t.Errorf("the destination, whose deploy may be running, must be fenced: %+v", fences)
	}
	// the destination's deploy then reports success: the newer deploy decides, so that copy is a stray
	e.report(mv.DeployJobID, models.JobStatusCompleted)
	e.assertOnlyOne("good")
}

func TestMove_RemovedDestinationNodeCountsAsEmpty(t *testing.T) {
	e := newMoveEnv(t)
	mv := e.start()
	e.setStatus(mv.DeployJobID, models.JobStatusRunning)
	e.db.Where("id = ?", "other").Delete(&models.Node{})
	e.db.Model(&models.Job{}).Where("id = ?", mv.DeployJobID).Update("status", models.JobStatusFailed)
	e.js.reconcileMovesNow()
	if n := len(e.jobs(moveResumeOp)); n != 1 {
		t.Errorf("with the destination gone, nothing can run there: want a resume job, have %d", n)
	}
}

// ---- the scripts the nodes run ----

type fakeBin struct {
	dir, log string
}

func newFakeBin(t *testing.T, docker, curl string) *fakeBin {
	t.Helper()
	dir := t.TempDir()
	f := &fakeBin{dir: dir, log: filepath.Join(dir, "calls")}
	writeFile(t, filepath.Join(dir, "docker"), "#!/bin/sh\nprintf '%s\\n' \"docker $*\" >> \"$CALL_LOG\"\n"+docker)
	writeFile(t, filepath.Join(dir, "curl"), "#!/bin/sh\nprintf '%s\\n' \"curl $*\" >> \"$CALL_LOG\"\n"+curl)
	for _, n := range []string{"docker", "curl"} {
		if err := os.Chmod(filepath.Join(dir, n), 0755); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

func (f *fakeBin) run(script string, env []string) (string, error) {
	cmd := exec.Command("sh", "-c", script)
	cmd.Env = append(os.Environ(), append(env, "PATH="+f.dir+":"+os.Getenv("PATH"), "CALL_LOG="+f.log)...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func TestMoveSnapshotScript_NeverRestartsTheSourceItself(t *testing.T) {
	dir := t.TempDir()
	data := filepath.Join(dir, "data")
	os.MkdirAll(data, 0755)
	f := newFakeBin(t, "case \"$1\" in inspect) echo true;; run) printf archive;; esac\n", "echo 'boom' >&2; exit 22\n")
	pl := ResolvedPlugin{PluginID: "redis", ContainerName: "app-redis", Image: "redis",
		Snapshot: &SnapshotSpec{DataDir: data, StateDir: filepath.Join(dir, "state"), URL: "http://hub", Token: "t"}}
	script, env := BuildSnapshotCommand(pl, models.SnapshotMove, "job")
	if _, err := f.run(script, env); err == nil {
		t.Fatal("an upload that fails must fail the job")
	}
	calls := readFile(f.log)
	if !strings.Contains(calls, "docker stop app") {
		t.Fatalf("the source was not frozen:\n%s", calls)
	}
	if strings.Contains(calls, "docker start") {
		t.Fatalf("the snapshot script restarted the source on its own; only the Hub's resume may:\n%s", calls)
	}
}

func TestMoveSnapshotScript_FreezesEachPluginWithoutTouchingTheOthers(t *testing.T) {
	// the first plugin's job stops the app and its plugin; the second finds the app already stopped and still works
	dir := t.TempDir()
	data := filepath.Join(dir, "data")
	os.MkdirAll(data, 0755)
	f := newFakeBin(t, "case \"$1\" in stop) [ \"$2\" = app ] && exit 1;; run) printf archive;; esac\n", "echo '{\"generation\":2}'\n")
	pl := ResolvedPlugin{PluginID: "kv", ContainerName: "app-kv", Image: "kv",
		Snapshot: &SnapshotSpec{DataDir: data, StateDir: filepath.Join(dir, "state"), URL: "http://hub", Token: "t"}}
	script, env := BuildSnapshotCommand(pl, models.SnapshotMove, "job")
	if out, err := f.run(script, env); err != nil {
		t.Fatalf("a second plugin's snapshot must not fail because the app is already stopped: %v\n%s", err, out)
	}
	if calls := readFile(f.log); strings.Contains(calls, "docker rm") || strings.Contains(calls, "docker start") {
		t.Errorf("unexpected calls:\n%s", calls)
	}
}

func TestResumeScript_StartsNothingUnlessTheHubAllows(t *testing.T) {
	e := newMoveEnv(t)
	mv := e.start()
	p := e.project1()
	script, env := resumeCommand(&p, mv)
	if !strings.Contains(strings.Join(env, " "), "ASDL_MOVE_TOKEN="+MoveToken("hub-secret", mv.ID)) {
		t.Errorf("the resume job must carry the move's token: %v", env)
	}

	denied := newFakeBin(t, "case \"$1\" in ps) echo c1;; inspect) echo true;; esac\n", "exit 22\n")
	if _, err := denied.run(script, env); err == nil {
		t.Fatal("resume must fail when the Hub does not confirm")
	}
	if strings.Contains(readFile(denied.log), "docker start") {
		t.Fatalf("a refused resume started containers:\n%s", readFile(denied.log))
	}

	allowed := newFakeBin(t, "case \"$1\" in ps) echo c1;; inspect) echo true;; esac\n", "echo '{}'\n")
	if out, err := allowed.run(script, env); err != nil {
		t.Fatalf("resume failed: %v\n%s", err, out)
	}
	calls := readFile(allowed.log)
	plugin, app := strings.Index(calls, "docker start c1"), strings.Index(calls, "docker start chat")
	if plugin < 0 || app < plugin {
		t.Fatalf("want the plugins started before the app:\n%s", calls)
	}
	if !strings.Contains(calls, "/api/v1/moves/"+mv.ID+"/resume-ok") {
		t.Errorf("the Hub was not asked:\n%s", calls)
	}
}

func TestFenceScript_FailsWhileAnyContainerRemains(t *testing.T) {
	p := &models.Project{ID: "p1", Name: "chat"}
	script := fenceCommand(p)
	gone := newFakeBin(t, "case \"$1\" in ps) ;; esac\n", "")
	if out, err := gone.run(script, nil); err != nil || !strings.Contains(out, "fenced") {
		t.Fatalf("an empty node is fenced: %v %s", err, out)
	}
	stuck := newFakeBin(t, "case \"$1\" in ps) echo abc123;; esac\n", "")
	if _, err := stuck.run(script, nil); err == nil {
		t.Fatal("a container that survives removal must fail the fence")
	}
}
