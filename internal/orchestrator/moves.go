package orchestrator

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/asdl/hub/internal/nodes"
	"github.com/asdl/hub/internal/notify"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/asdl/hub/internal/models"
)

// Planned moves of projects whose plugins keep snapshots.
//
// The rule that makes a move safe is: the Hub never lets a second copy of the project run until it knows the
// first one is stopped, and never restarts the first one until it knows the second one holds nothing.
//
//	active       the source is frozen and snapshotted (one job per plugin); the destination's deploy waits
//	             for every one of them, restores, and starts.
//	committed    the destination deploy succeeded. The project now lives there; the source copy is removed.
//	rolling_back anything went wrong (a snapshot job failed or was interrupted, the deploy failed, the move
//	             timed out). The source stays stopped. A fence job on the destination removes everything the
//	             project has there; only when that job has finished (or when the destination's deploy was
//	             cancelled before any node claimed it) is the destination known to be empty.
//	resuming     a resume job starts the source again. Its script first asks the Hub whether that is still
//	             allowed, so a job that runs late (its node was offline, a newer move began) starts nothing.
//	recovered    the source runs the project again.
//	superseded   a person redeployed by hand before the move settled.
//
// Every step is a job scoped to the project, so on one node they run in the order they were queued, behind a
// job of the same project that is still running. Reports can arrive late or twice; reconcile derives what to do
// from the stored state, so it is safe to call as often as needed (on every job report and once a minute).

// moveDeadline is how long a move may stay active before it is rolled back. The destination's own wait for a
// snapshot is 90 seconds per plugin, so a move that takes this long is stuck.
var moveDeadline = 20 * time.Minute

// moveMaxAttempts bounds how often a fence or resume job is queued again after it failed.
const moveMaxAttempts = 5

const (
	moveFenceOp  = "move-fence"
	moveResumeOp = "move-resume"
)

// MoveToken is what a node's resume job presents to the Hub. It only works for that move.
func MoveToken(secret, moveID string) string {
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte("asdl-hub/move/v1\x00" + moveID))
	return hex.EncodeToString(m.Sum(nil))
}

// moveCoordinator drives moves. It only needs the database; the callbacks are optional.
type moveCoordinator struct {
	db            *gorm.DB
	routesChanged func()
}

func (m *moveCoordinator) nodeName(id string) string {
	var node models.Node
	if m.db.Select("hostname").First(&node, "id = ?", id).Error != nil {
		return "an unknown node"
	}
	return node.Hostname
}

// unresolvedMove returns the move that still decides where the project may run, if any.
func unresolvedMove(db *gorm.DB, projectID string) *models.Move {
	var mv models.Move
	err := db.Where("project_id = ? AND phase IN ?", projectID,
		[]string{models.MovePhaseActive, models.MovePhaseRollingBack, models.MovePhaseResuming}).
		Order("created_at DESC").First(&mv).Error
	if err != nil {
		return nil
	}
	return &mv
}

func (m *moveCoordinator) byDeployment(depID string) *models.Move {
	var mv models.Move
	if depID == "" || m.db.First(&mv, "deployment_id = ?", depID).Error != nil {
		return nil
	}
	return &mv
}

func snapshotJobIDs(mv *models.Move) []string {
	if mv.SnapshotJobs == "" {
		return nil
	}
	return strings.Split(mv.SnapshotJobs, ",")
}

func hasString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// moveForSnapshotJob returns the move a final-snapshot job belongs to.
func moveForSnapshotJob(db *gorm.DB, jobID string) *models.Move {
	if jobID == "" {
		return nil
	}
	var mvs []models.Move
	db.Where("snapshot_jobs LIKE ?", "%"+jobID+"%").Find(&mvs)
	for i := range mvs {
		if hasString(snapshotJobIDs(&mvs[i]), jobID) {
			return &mvs[i]
		}
	}
	return nil
}

// transition moves mv from one phase to another, only if nobody else moved it first.
func (m *moveCoordinator) transition(mv *models.Move, from, to string, extra map[string]interface{}) bool {
	updates := map[string]interface{}{"phase": to, "updated_at": time.Now()}
	for k, v := range extra {
		updates[k] = v
	}
	res := m.db.Model(&models.Move{}).Where("id = ? AND phase = ?", mv.ID, from).Updates(updates)
	if res.Error != nil || res.RowsAffected == 0 {
		return false
	}
	m.db.First(mv, "id = ?", mv.ID)
	return true
}

// cancelIfPending cancels a job that no node has claimed yet and reports whether it did. A job that was
// cancelled this way certainly never ran.
func (m *moveCoordinator) cancelIfPending(jobID string, why string) bool {
	if jobID == "" {
		return false
	}
	var job models.Job
	if m.db.First(&job, "id = ?", jobID).Error != nil || job.Status != models.JobStatusPending {
		return false
	}
	now := time.Now()
	job.Status, job.CompletedAt, job.Environment = models.JobStatusCancelled, &now, nil // secrets are not kept
	job.Logs += "\n" + why
	// Only if still pending: a node may have claimed it in the meantime.
	res := m.db.Model(&models.Job{}).Where("id = ? AND status = ?", jobID, models.JobStatusPending).
		Select("status", "completed_at", "environment", "logs").Updates(&job)
	return res.Error == nil && res.RowsAffected > 0
}

func (m *moveCoordinator) jobStatus(id string) string {
	var j models.Job
	if id == "" || m.db.Select("status").First(&j, "id = ?", id).Error != nil {
		return ""
	}
	return j.Status
}

// rollback abandons an active move. The source stays as it is (possibly stopped); reconcile restarts it once
// the destination is proven empty.
func (m *moveCoordinator) rollback(mv *models.Move, reason string) {
	if !m.transition(mv, models.MovePhaseActive, models.MovePhaseRollingBack, map[string]interface{}{"note": reason}) {
		return
	}
	log.Printf("↩️ Move %s of %s is rolled back: %s", mv.ID, mv.ProjectID, reason)
	for _, id := range snapshotJobIDs(mv) {
		m.cancelIfPending(id, "The move was rolled back before this ran.")
	}
	if m.cancelIfPending(mv.DeployJobID, "The move was rolled back before this ran.") {
		m.db.Model(&models.Move{}).Where("id = ?", mv.ID).Update("dest_clean", true)
	}
	m.db.Model(&models.Deployment{}).Where("id = ? AND status = ?", mv.DeploymentID, models.DeploymentStatusPending).
		Update("status", models.DeploymentStatusFailed)
	m.db.First(mv, "id = ?", mv.ID)
	var project models.Project
	name := mv.ProjectID
	if m.db.Select("name").First(&project, "id = ?", mv.ProjectID).Error == nil {
		name = project.Name
	}
	notify.Send(notify.Event{
		Type: notify.EventDeployFailed, Level: notify.LevelWarning,
		Title:     name + " move failed",
		Message:   fmt.Sprintf("Moving %s from %s to %s failed (%s). %s stays stopped until %s is confirmed empty, then it is started again.", name, m.nodeName(mv.SourceNodeID), m.nodeName(mv.TargetNodeID), reason, m.nodeName(mv.SourceNodeID), m.nodeName(mv.TargetNodeID)),
		ProjectID: mv.ProjectID, Project: name,
	})
	m.reconcile(mv, time.Now())
}

// fenceCommand removes everything of the project from a node and fails unless nothing is left.
func fenceCommand(p *models.Project) string {
	var b strings.Builder
	b.WriteString(BuildRemoveProjectCommand(p))
	fmt.Fprintf(&b, "docker rm -f %s >/dev/null 2>&1 || true\n", shellQuote(p.Name+"-asdl-previous"))
	fmt.Fprintf(&b, "LEFT=$(docker ps -aq --filter %s; docker ps -aq --filter %s)\n", shellQuote("label=asdl.project="+p.ID), shellQuote("name=^/"+p.Name+"$"))
	b.WriteString("if [ -n \"$LEFT\" ]; then echo 'project containers are still present'; exit 1; fi\n")
	b.WriteString("echo 'fenced: nothing of the project is left on this node'\n")
	return b.String()
}

// resumeCommand starts the source's containers again, but only if the Hub still allows it.
func resumeCommand(p *models.Project, mv *models.Move) (string, []string) {
	var b strings.Builder
	b.WriteString("set -eu\n")
	fmt.Fprintf(&b, "curl -fsS --max-time 30 -H \"Authorization: Bearer $ASDL_MOVE_TOKEN\" %s >/dev/null || { echo 'the Hub did not allow resuming this copy'; exit 1; }\n",
		shellQuote(snapshotHub.URL+"/api/v1/moves/"+mv.ID+"/resume-ok"))
	fmt.Fprintf(&b, "for c in $(docker ps -aq --filter label=asdl.companion-of=%s); do docker start \"$c\" >/dev/null; done\n", p.ID)
	fmt.Fprintf(&b, "docker start %s >/dev/null\n", shellQuote(p.Name))
	b.WriteString("sleep 3\n")
	fmt.Fprintf(&b, "[ \"$(docker inspect -f '{{.State.Running}}' %s)\" = true ] || { echo 'the application did not stay up'; exit 1; }\n", shellQuote(p.Name))
	b.WriteString("echo 'resumed'\n")
	return b.String(), []string{"ASDL_MOVE_TOKEN=" + MoveToken(snapshotHub.Secret, mv.ID)}
}

func (m *moveCoordinator) queueScoped(node, op, command string, env []string, project *models.Project) (*models.Job, error) {
	job := &models.Job{
		ID: uuid.New().String(), NodeID: node, Type: models.JobTypeCommand, Status: models.JobStatusPending,
		Command: command, Environment: env, Timeout: 300, MaxRetries: 0, CreatedAt: time.Now(),
		Scope: models.AppScope(project.ID), Payload: &models.JobPayload{Operation: op},
	}
	return job, m.db.Create(job).Error
}

// reconcile moves mv one step forward if what the database says allows it.
func (m *moveCoordinator) reconcile(mv *models.Move, now time.Time) {
	m.db.First(mv, "id = ?", mv.ID)
	if !mv.Unresolved() {
		return
	}
	var project models.Project
	if err := m.db.First(&project, "id = ?", mv.ProjectID).Error; err != nil {
		m.transition(mv, mv.Phase, models.MovePhaseSuperseded, map[string]interface{}{"note": "project is gone"})
		return
	}
	// A deploy dispatched since (by hand) decides where the project runs now; stop steering.
	if project.DeploymentID != mv.DeploymentID && mv.Phase != models.MovePhaseActive {
		if m.transition(mv, mv.Phase, models.MovePhaseSuperseded, map[string]interface{}{"note": "a newer deploy took over"}) {
			m.cancelIfPending(mv.ResumeJobID, "A newer deploy took over.")
		}
		return
	}

	switch mv.Phase {
	case models.MovePhaseActive:
		switch m.jobStatus(mv.DeployJobID) {
		case models.JobStatusFailed, models.JobStatusCancelled:
			m.rollback(mv, "the deploy on the new node did not succeed")
			return
		case models.JobStatusPending, models.JobStatusRunning:
			for _, id := range snapshotJobIDs(mv) {
				if st := m.jobStatus(id); st == models.JobStatusFailed || st == models.JobStatusCancelled {
					m.rollback(mv, "a final snapshot of the source did not finish")
					return
				}
			}
			if now.Sub(mv.CreatedAt) > moveDeadline {
				m.rollback(mv, "the move took longer than "+moveDeadline.String())
			}
		}
	case models.MovePhaseRollingBack:
		if !mv.DestClean {
			switch m.jobStatus(mv.FenceJobID) {
			case models.JobStatusCompleted:
			case models.JobStatusPending, models.JobStatusRunning:
				return
			default: // never queued, failed, or cancelled
				if mv.FenceAttempts >= moveMaxAttempts {
					return
				}
				var target models.Node
				if m.db.First(&target, "id = ?", mv.TargetNodeID).Error != nil {
					break // the destination node was removed from the Hub: nothing can run there
				}
				job, err := m.queueScoped(target.ID, moveFenceOp, fenceCommand(&project), nil, &project)
				if err != nil {
					log.Printf("⚠️ Could not queue the fence for move %s: %v", mv.ID, err)
					return
				}
				m.db.Model(&models.Move{}).Where("id = ? AND phase = ?", mv.ID, models.MovePhaseRollingBack).
					Updates(map[string]interface{}{"fence_job_id": job.ID, "fence_attempts": mv.FenceAttempts + 1})
				return
			}
		}
		m.startResume(mv, &project)
	case models.MovePhaseResuming:
		switch m.jobStatus(mv.ResumeJobID) {
		case models.JobStatusCompleted:
			if m.transition(mv, models.MovePhaseResuming, models.MovePhaseRecovered, nil) {
				m.db.Model(&project).Updates(map[string]interface{}{"status": "running", "health_status": "unknown"})
				log.Printf("✅ %s is running on %s again after its move was abandoned", project.Name, m.nodeName(mv.SourceNodeID))
				notify.Send(notify.Event{
					Type: notify.EventDeploySucceeded, Level: notify.LevelWarning,
					Title:     project.Name + " is back on " + m.nodeName(mv.SourceNodeID),
					Message:   fmt.Sprintf("The move to %s did not finish; %s runs on %s again.", m.nodeName(mv.TargetNodeID), project.Name, m.nodeName(mv.SourceNodeID)),
					ProjectID: project.ID, Project: project.Name,
				})
				if m.routesChanged != nil {
					go m.routesChanged()
				}
			}
		case models.JobStatusPending, models.JobStatusRunning:
		default:
			if mv.ResumeAttempts < moveMaxAttempts {
				m.startResume(mv, &project)
			}
		}
	}
}

// startResume queues the job that starts the source again.
func (m *moveCoordinator) startResume(mv *models.Move, project *models.Project) {
	var source models.Node
	if m.db.First(&source, "id = ?", mv.SourceNodeID).Error != nil {
		m.transition(mv, mv.Phase, models.MovePhaseSuperseded, map[string]interface{}{"note": "the source node was removed"})
		return
	}
	cmd, env := resumeCommand(project, mv)
	job, err := m.queueScoped(source.ID, moveResumeOp, cmd, env, project)
	if err != nil {
		log.Printf("⚠️ Could not queue the resume for move %s: %v", mv.ID, err)
		return
	}
	res := m.db.Model(&models.Move{}).Where("id = ? AND phase IN ?", mv.ID, []string{models.MovePhaseRollingBack, models.MovePhaseResuming}).
		Updates(map[string]interface{}{"phase": models.MovePhaseResuming, "resume_job_id": job.ID,
			"resume_attempts": mv.ResumeAttempts + 1, "updated_at": time.Now()})
	if res.Error != nil || res.RowsAffected == 0 {
		m.cancelIfPending(job.ID, "The move changed before this was queued.")
	}
}

// reconcileAll is the once-a-minute pass: it catches jobs that were interrupted or that nobody reported on.
func (m *moveCoordinator) reconcileAll(now time.Time) {
	var mvs []models.Move
	m.db.Where("phase IN ?", []string{models.MovePhaseActive, models.MovePhaseRollingBack, models.MovePhaseResuming}).Find(&mvs)
	for i := range mvs {
		m.reconcile(&mvs[i], now)
	}
}

// jobReported is called for every reported job: it advances any move that was waiting for it.
func (m *moveCoordinator) jobReported(job *models.Job) {
	if job.Payload != nil && (job.Payload.Operation == moveFenceOp || job.Payload.Operation == moveResumeOp) {
		var mv models.Move
		if m.db.Where("fence_job_id = ? OR resume_job_id = ?", job.ID, job.ID).First(&mv).Error == nil {
			m.reconcile(&mv, time.Now())
		}
		return
	}
	if mv := moveForSnapshotJob(m.db, job.ID); mv != nil && mv.Phase == models.MovePhaseActive {
		m.reconcile(mv, time.Now())
	}
}

// deployFinished decides what a finished destination deploy means for its move. It reports whether the caller
// should carry on with the usual handling of a finished deploy (record the project on the new node).
func (m *moveCoordinator) deployFinished(mv *models.Move, succeeded bool) (proceed bool) {
	if mv.Phase == models.MovePhaseActive {
		if succeeded {
			if m.transition(mv, models.MovePhaseActive, models.MovePhaseCommitted, nil) {
				return true
			}
			// lost the race against a rollback: handled as a late completion below
			m.db.First(mv, "id = ?", mv.ID)
		} else {
			return true // the caller records the failure, then calls rollbackAfterFailure
		}
	}
	if mv.Phase == models.MovePhaseCommitted {
		return succeeded
	}
	if !succeeded {
		return false
	}
	// Late success: the move was given up, but the destination did start the project. That copy is not the
	// project's home, so it is fenced again, and the source may not be started until that is done.
	log.Printf("⚠️ The deploy of move %s finished on %s after the move was abandoned; removing that copy", mv.ID, m.nodeName(mv.TargetNodeID))
	m.db.Model(&models.Move{}).Where("id = ?", mv.ID).Updates(map[string]interface{}{
		"phase": models.MovePhaseRollingBack, "dest_clean": false, "fence_job_id": "", "fence_attempts": 0, "updated_at": time.Now()})
	m.db.First(mv, "id = ?", mv.ID)
	notify.Send(notify.Event{
		Type: notify.EventDeployFailed, Level: notify.LevelWarning,
		Title:     "A move finished late and was undone",
		Message:   fmt.Sprintf("The deploy on %s finished after its move had been abandoned; that copy is being removed.", m.nodeName(mv.TargetNodeID)),
		ProjectID: mv.ProjectID,
	})
	m.reconcile(mv, time.Now())
	return false
}

// supersede is used when a person redeploys by hand while a move is unresolved. The new deploy runs on the
// source, so the destination is fenced at the same time; the person has taken responsibility for the rest.
func (m *moveCoordinator) supersede(mv *models.Move, project *models.Project) {
	if !m.transition(mv, mv.Phase, models.MovePhaseSuperseded, map[string]interface{}{"note": "redeployed by hand"}) {
		return
	}
	for _, id := range snapshotJobIDs(mv) {
		m.cancelIfPending(id, "The move was replaced by a manual deploy.")
	}
	m.cancelIfPending(mv.ResumeJobID, "The move was replaced by a manual deploy.")
	if !m.cancelIfPending(mv.DeployJobID, "The move was replaced by a manual deploy.") {
		if _, err := m.queueScoped(mv.TargetNodeID, moveFenceOp, fenceCommand(project), nil, project); err != nil {
			log.Printf("⚠️ Could not queue the fence for superseded move %s: %v", mv.ID, err)
		}
	}
}

// ---------- node-facing route ----------

type MoveService struct{ db *gorm.DB }

func NewMoveService(db *gorm.DB) *MoveService { return &MoveService{db: db} }

// ResumeOK handles GET /moves/:move/resume-ok. A resume job calls it right before it starts the source, and
// proceeds only on 200: the move must be waiting to resume, on that source, with no newer deploy since.
func (s *MoveService) ResumeOK(c *gin.Context) {
	if !SnapshotsConfigured() {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "not set up"})
		return
	}
	id := c.Param("move")
	given := strings.TrimPrefix(c.GetHeader("Authorization"), "Bearer ")
	if !hmac.Equal([]byte(given), []byte(MoveToken(snapshotHub.Secret, id))) {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "bad token"})
		return
	}
	var mv models.Move
	if err := s.db.First(&mv, "id = ?", id).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "no such move"})
		return
	}
	node, err := nodes.NodeByAddress(s.db, c)
	if err != nil || node.ID != mv.SourceNodeID {
		c.JSON(http.StatusConflict, gin.H{"error": "this node is not the source of the move"})
		return
	}
	var project models.Project
	if s.db.First(&project, "id = ?", mv.ProjectID).Error != nil || project.NodeID != mv.SourceNodeID || project.DeploymentID != mv.DeploymentID {
		c.JSON(http.StatusConflict, gin.H{"error": "the project has moved on"})
		return
	}
	if mv.Phase != models.MovePhaseResuming {
		c.JSON(http.StatusConflict, gin.H{"error": "the move is " + mv.Phase})
		return
	}
	c.JSON(http.StatusOK, gin.H{"resume": true})
}
