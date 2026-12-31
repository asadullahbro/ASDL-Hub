package orchestrator

import (
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/asdl/hub/internal/nodes"
	"github.com/asdl/hub/internal/notify"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/asdl/hub/internal/models"
)

type JobService struct {
	db *gorm.DB
	// onRoutesChanged is called after a deploy changes which node serves a
	// project, so nginx can be regenerated. Optional.
	onRoutesChanged func()

	// logs carries a running job's output to the browsers watching it
	logs *JobLogHub

	// moves settles planned moves of projects with snapshots (moves.go)
	moves *moveCoordinator
}

// SetRoutesChangedHook registers fn to run (in the background) whenever a
// finished deploy changes a project's status or node.
func (s *JobService) SetRoutesChangedHook(fn func()) {
	s.onRoutesChanged = fn
}

func NewJobService(db *gorm.DB) *JobService {
	s := &JobService{
		db:   db,
		logs: NewJobLogHub(),
	}
	s.moves = &moveCoordinator{db: db, routesChanged: func() { s.routesChanged() }}
	return s
}

func (s *JobService) Create(c *gin.Context) {
	var req struct {
		NodeID      string             `json:"node_id" binding:"required"`
		Type        string             `json:"type" binding:"required"`
		Command     string             `json:"command" binding:"required"`
		WorkingDir  string             `json:"working_dir"`
		Environment []string           `json:"environment"`
		Timeout     int                `json:"timeout"`
		Payload     *models.JobPayload `json:"payload,omitempty"`
	}

	if err := c.BindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	var node models.Node
	if err := s.db.First(&node, "id = ?", req.NodeID).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "node not found"})
		return
	}

	job := &models.Job{
		ID:          uuid.New().String(),
		NodeID:      req.NodeID,
		Type:        req.Type,
		Status:      models.JobStatusPending,
		Command:     req.Command,
		Payload:     req.Payload,
		WorkingDir:  req.WorkingDir,
		Environment: req.Environment,
		Timeout:     req.Timeout,
		MaxRetries:  3,
		CreatedAt:   time.Now(),
	}

	if err := s.db.Create(job).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	c.JSON(http.StatusCreated, job)
}

// Claim hands the calling node its next pending job. Which node is calling
// comes from the connection's address alone: a node_id in the query (old
// agents send one) is ignored, so a node can never claim another node's jobs,
// which carry that node's secret environment variables.
func (s *JobService) Claim(c *gin.Context) {
	found, err := nodes.NodeByAddress(s.db, c)
	if err != nil {
		log.Printf("Node not found: %v", err)
		c.JSON(http.StatusNotFound, gin.H{"error": "node not found"})
		return
	}
	job := s.nextJob(found, time.Now())
	if job == nil {
		c.JSON(http.StatusNoContent, nil)
		return
	}
	c.JSON(http.StatusOK, job)
}

// parallelJobMinFreeMemory is how much memory a node must have free (by its last heartbeat) for a job to start
// beside ones already running. The first job always starts.
const parallelJobMinFreeMemory = 1536 << 20

// roomForAnotherJob reports whether node has the resources to start a job beside the ones it is running: enough
// free memory, and a load below its core count. What the node hasn't reported doesn't hold a job back.
func roomForAnotherJob(node *models.Node) bool {
	if node.MemoryTotal > 0 && node.MemoryTotal-node.MemoryUsed < parallelJobMinFreeMemory {
		return false
	}
	if node.CPU > 0 && node.LoadAvg1 >= float64(node.CPU) {
		return false
	}
	return true
}

// nextJob claims the oldest pending job on node that may start now, or returns nil. A node runs up to its
// JobLimit jobs at once; jobs on the same scope (one app) never overlap, and a job without a scope only starts
// on an idle node and keeps later jobs from overtaking it. Live log streams run beside everything, as before.
func (s *JobService) nextJob(node *models.Node, now time.Time) *models.Job {
	var agentStarted time.Time // zero: count every running job
	if node.AgentStartedAt != nil {
		agentStarted = *node.AgentStartedAt
	}
	var running []models.Job
	s.db.Select("id", "type", "scope").
		Where("node_id = ? AND status = ? AND type <> ? AND (started_at IS NULL OR started_at >= ?)",
			node.ID, models.JobStatusRunning, models.JobTypeLogsFollow, agentStarted).
		Find(&running)
	busy := make(map[string]bool, len(running))
	for _, r := range running {
		busy[r.Scope] = true
	}
	_, exclusive := busy[""]

	var pending []models.Job
	s.db.Where("node_id = ? AND status = ?", node.ID, models.JobStatusPending).
		Order("created_at ASC").Limit(100).Find(&pending)

	limit := node.JobLimit()
	queueBlocked := false // a job ahead must start first, so only log streams may go
	for i := range pending {
		job := &pending[i]
		if job.Type != models.JobTypeLogsFollow {
			if queueBlocked || exclusive || len(running) >= limit {
				continue
			}
			if len(running) > 0 {
				if job.Scope == "" {
					queueBlocked = true // it runs alone: wait for the node to be idle
					continue
				}
				if busy[job.Scope] {
					continue // that app already has a job running
				}
				if !roomForAnotherJob(node) {
					queueBlocked = true
					continue
				}
			}
		}
		// Claim it unless another request just did.
		res := s.db.Model(&models.Job{}).Where("id = ? AND status = ?", job.ID, models.JobStatusPending).
			Updates(map[string]interface{}{"status": models.JobStatusRunning, "started_at": now})
		if res.Error != nil || res.RowsAffected == 0 {
			continue
		}
		job.Status = models.JobStatusRunning
		job.StartedAt = &now
		return job
	}
	return nil
}

func (s *JobService) Complete(c *gin.Context) {
	jobID := c.Param("id")

	vpnIP, exists := c.Get("vpn_ip")
	if !exists {
		vpnIP = c.ClientIP()
	}

	var req struct {
		Status   string `json:"status"`
		Logs     string `json:"logs"`
		ExitCode int    `json:"exit_code"`
		// What the agent learned about the image of a deploy; absent from older agents.
		ErrorCode      string   `json:"error_code"`
		ImagePlatforms []string `json:"image_platforms"`
		ImageArch      string   `json:"image_arch"`
	}

	if err := c.BindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	var job models.Job
	if err := s.db.First(&job, "id = ?", jobID).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "job not found"})
		return
	}

	// The completing caller must actually BE the node the job was assigned
	// to. The old check ("id = job.NodeID OR vpn_ip = vpnIP") matched the
	// first clause unconditionally — job.NodeID is always a valid node id —
	// so any caller who knew a job ID could mark it complete regardless of
	// which node they were calling from.
	var node models.Node
	if err := s.db.First(&node, "vpn_ip = ?", vpnIP).Error; err != nil || node.ID != job.NodeID {
		c.JSON(http.StatusForbidden, gin.H{"error": "not authorized"})
		return
	}

	// Agents retry a report that didn't get through, so the same one can arrive twice (the first reached the
	// Hub but its answer was lost). Acting on it again would announce the deploy twice and queue a second
	// clean-up; a late report that changes the outcome (the Hub gave up on a job that then finished) still counts.
	if job.CompletedAt != nil && job.Status == req.Status {
		c.JSON(http.StatusOK, gin.H{"status": "ok", "duplicate": true})
		return
	}

	// An agent uninstalls itself once this is accepted, and the Hub has already told someone that it didn't.
	if job.Type == models.JobTypeAgentUninstall && job.Status == models.JobStatusCancelled {
		c.JSON(http.StatusConflict, gin.H{"error": "the Hub no longer waits for this uninstall"})
		return
	}

	job.Status = req.Status
	job.Logs = req.Logs
	job.ExitCode = req.ExitCode
	job.ErrorCode = req.ErrorCode
	now := time.Now()
	job.CompletedAt = &now
	// The environment can hold secrets and is only needed while the job runs.
	job.Environment = nil
	s.db.Save(&job)
	s.logs.Finish(job.ID, job.Status)

	// Failovers and migrations are deploy jobs now; older ones used the
	// migrate_start/failover_start types. Either way the job ID links them.
	{
		var migration models.Migration
		if err := s.db.Where("job_id = ?", job.ID).First(&migration).Error; err == nil {
			if job.Status == models.JobStatusCompleted {
				migration.Status = models.MigrationStatusCompleted
			} else {
				migration.Status = models.MigrationStatusFailed
			}
			completedAt := now
			migration.CompletedAt = &completedAt
			s.db.Save(&migration)
			log.Printf("✅ Migration %s marked as %s", migration.ID, migration.Status)
		}
	}

	if job.Type == models.JobTypeDeploy {
		s.completeDeploy(&job, now, req.ImagePlatforms, req.ImageArch)
	}
	s.moves.jobReported(&job)

	c.JSON(http.StatusOK, gin.H{"status": "ok"})
}

// completeDeploy records a finished deploy job on its deployment records and
// project. On success the project is marked running on the job's node, and if
// it previously ran on another node, the old container there is removed (the
// job waits for that node if it is offline).
func (s *JobService) completeDeploy(job *models.Job, now time.Time, imagePlatforms []string, imageArch string) {
	succeeded := job.Status == models.JobStatusCompleted

	var dep models.Deployment
	if err := s.db.Where("job_id = ?", job.ID).First(&dep).Error; err != nil {
		log.Printf("⚠️ No deployment record for deploy job %s: %v", job.ID, err)
		return
	}
	depStatus := models.DeploymentStatusCompleted
	if !succeeded {
		depStatus = models.DeploymentStatusFailed
	}
	s.db.Model(&dep).Updates(map[string]interface{}{
		"status":       depStatus,
		"logs":         job.Logs,
		"started_at":   job.StartedAt,
		"completed_at": now,
	})

	oidcStatus := "succeeded"
	if !succeeded {
		oidcStatus = "failed"
	}
	s.db.Model(&models.OIDCDeployment{}).Where("job_id = ?", job.ID).Update("status", oidcStatus)

	var project models.Project
	q := s.db.Where("id = ?", dep.ProjectID)
	if dep.ProjectID == "" {
		q = s.db.Where("repository = ?", dep.Repository)
	}
	if err := q.First(&project).Error; err != nil {
		log.Printf("⚠️ No project for deployment %s: %v", dep.ID, err)
		return
	}
	s.learnPlatforms(&project, job, succeeded, imagePlatforms, imageArch)

	// A newer deploy has been dispatched since this one; let that one decide
	// where the project runs. But if this one succeeded on a node that the
	// newer deploy is not using, its container is now a stray copy of the
	// project (two bots on one token, for example): remove it.
	if project.DeploymentID != "" && project.DeploymentID != dep.ID {
		if succeeded {
			s.removeStrayCopy(&project, &dep, job.NodeID, now)
		}
		return
	}

	// The destination of a planned move with snapshots: the move decides what its outcome means.
	if mv := s.moves.byDeployment(dep.ID); mv != nil {
		if !s.moves.deployFinished(mv, succeeded) {
			return
		}
		if !succeeded {
			defer s.moves.rollback(mv, "the deploy on the new node failed")
		}
	}

	// An image that cannot run on the node is not a broken app: put it where it can run.
	retried, archNote := false, ""
	if !succeeded && job.ErrorCode == models.ErrorCodeArchMismatch {
		retried, archNote = s.retryOnCompatibleNode(&project, &dep, job, now)
	}

	if !succeeded {
		log.Printf("❌ Deploy of %s failed on node %s (job %s, %s)", project.Name, job.NodeID, job.ID, dep.Trigger)
		msg := fmt.Sprintf("Deploying %s on %s failed.", project.Name, s.nodeName(job.NodeID))
		switch project.NodeID {
		case "":
		case job.NodeID:
			msg += " Check the previous container and deployment logs."
		default:
			msg += fmt.Sprintf(" Check the copy on %s; it may have been stopped for a final snapshot.", s.nodeName(project.NodeID))
		}
		if archNote != "" {
			msg += " " + archNote
		}
		notify.Send(notify.Event{
			Type: notify.EventDeployFailed, Level: notify.LevelError,
			Title: project.Name + " failed to deploy", Message: msg,
			Fields:    deployFields(&dep, s.nodeName(job.NodeID)),
			Details:   lastLines(job.Logs, 8),
			URL:       notify.Link("/jobs?id=" + job.ID),
			ProjectID: project.ID, Project: project.Name, Node: s.nodeName(job.NodeID),
		})
		if retried {
			// A deploy on a node that can run the image is already queued.
			s.db.Model(&project).Updates(map[string]interface{}{"status": "deploying", "health_status": "unknown"})
		} else if project.NodeID == "" {
			// Never ran anywhere, so nothing is serving.
			s.db.Model(&project).Updates(map[string]interface{}{"status": "failed", "health_status": "unhealthy"})
		} else {
			// The project still points at its previous node. If that copy is
			// fine (a failed pull leaves it serving) health checks pass; if it
			// is down, the health checker fails over to a node not tried yet.
			s.db.Model(&project).Updates(map[string]interface{}{"status": "running", "health_status": "unknown"})
		}
		s.routesChanged()
		return
	}

	updates := map[string]interface{}{
		"status":        "running",
		"health_status": "unknown",
		"node_id":       job.NodeID,
		"image":         dep.ImageName,
		"last_deployed": now,
	}
	previousNode := project.NodeID
	s.db.Model(&project).Updates(updates)
	if project.AutoPort || len(project.Ports) == 0 {
		if mapping, ok := ParsePortMarker(job.Logs); ok {
			// A struct update, because Ports' JSON serializer doesn't run
			// for map updates.
			s.db.Model(&project).Select("ports", "auto_port").
				Updates(&models.Project{Ports: []string{mapping}, AutoPort: true})
		}
	}
	for pluginID, port := range ParsePluginPorts(job.Logs) {
		s.db.Model(&models.ProjectPlugin{}).Where("project_id = ? AND plugin_id = ?", project.ID, pluginID).
			Update("host_port", port)
	}
	log.Printf("✅ Deployed %s (%s) on node %s", project.Name, dep.ImageName, job.NodeID)
	// A failover is announced by the health checker (down, then back up).
	if dep.Trigger != TriggerFailover {
		node := s.nodeName(job.NodeID)
		msg := fmt.Sprintf("%s is running on %s.", project.Name, node)
		if previousNode != "" && previousNode != job.NodeID {
			msg = fmt.Sprintf("%s moved from %s to %s.", project.Name, s.nodeName(previousNode), node)
		}
		notify.Send(notify.Event{
			Type: notify.EventDeploySucceeded, Level: notify.LevelSuccess,
			Title: project.Name + " deployed", Message: msg,
			Fields:    deployFields(&dep, node),
			URL:       notify.Link("/projects"),
			ProjectID: project.ID, Project: project.Name, Node: node,
		})
	}

	if previousNode != "" && previousNode != job.NodeID {
		stop := &models.Job{
			ID:         uuid.New().String(),
			NodeID:     previousNode,
			Type:       models.JobTypeFailoverStop,
			Status:     models.JobStatusPending,
			Command:    BuildRemoveProjectCommand(&project),
			Scope:      models.AppScope(project.ID),
			MaxRetries: 2,
			CreatedAt:  now,
		}
		if err := s.db.Create(stop).Error; err != nil {
			log.Printf("⚠️ Failed to queue removal of old %s container on node %s: %v", project.Name, previousNode, err)
		}
	}
	s.routesChanged()
}

// learnPlatforms records what a deploy result says about the image's architectures. A successful deploy that
// lists platforms replaces what is known (so a rebuilt multi-arch image is noticed). An arch_mismatch records the
// platforms when the agent knows them, and otherwise that the node cannot run the image.
func (s *JobService) learnPlatforms(project *models.Project, job *models.Job, succeeded bool, platforms []string, arch string) {
	clean := models.CleanPlatforms(platforms)
	switch {
	case succeeded && len(clean) > 0:
		project.Platforms, project.IncompatibleNodes = clean, nil
	case job.ErrorCode == models.ErrorCodeArchMismatch:
		if len(clean) == 0 && models.NormalizeArch(arch) != "" {
			clean = []string{"linux/" + models.NormalizeArch(arch)}
		}
		if len(clean) > 0 {
			project.Platforms = clean
		} else if !hasString(project.IncompatibleNodes, job.NodeID) {
			project.IncompatibleNodes = append(append([]string{}, project.IncompatibleNodes...), job.NodeID)
		}
	default:
		return
	}
	s.db.Model(project).Select("platforms", "incompatible_nodes").Updates(&models.Project{Platforms: project.Platforms, IncompatibleNodes: project.IncompatibleNodes})
}

// retryOnCompatibleNode answers a deploy that failed with arch_mismatch. If the app is not serving from another
// node, it deploys the same image on the best node whose architecture the image supports. It returns whether it
// did, and otherwise a sentence saying why not.
func (s *JobService) retryOnCompatibleNode(project *models.Project, dep *models.Deployment, job *models.Job, now time.Time) (bool, string) {
	// A planned move is settled by its coordinator (the old copy keeps serving, or comes back).
	if s.moves.byDeployment(dep.ID) != nil {
		return false, ""
	}
	// If the app still runs fine on another online node, the failed deploy was only a move there: leave it.
	if project.NodeID != "" && project.NodeID != job.NodeID {
		var current models.Node
		if s.db.Scopes(models.Available).First(&current, "id = ?", project.NodeID).Error == nil {
			return false, ""
		}
	}
	if project.DeploymentID != "" && project.DeploymentID != dep.ID {
		return false, "" // a newer deploy has taken over
	}
	excluded := append([]string{job.NodeID}, project.IncompatibleNodes...)
	ranked := rankPlacements(placementCandidates(s.db, project, excluded, now))
	if len(ranked) == 0 {
		return false, NoCompatibleNodeMessage(project) + "."
	}
	target := ranked[0].Node
	trigger := dep.Trigger
	if trigger == "" || trigger == TriggerMigration {
		trigger = TriggerManual
	}
	if _, _, err := NewDeployer(s.db).Dispatch(project, &target, dep.ImageName, DeployMeta{
		Trigger: trigger, Repository: dep.Repository, Branch: dep.Branch, Commit: dep.Commit,
	}); err != nil {
		log.Printf("⚠️ Could not retry %s on %s after an architecture mismatch: %v", project.Name, target.Hostname, err)
		return false, ""
	}
	log.Printf("🏗️ %s's image does not run on %s (%s); retrying on %s", project.Name, s.nodeName(job.NodeID), project.Platforms, target.Hostname)
	return true, fmt.Sprintf("The image does not run on that node's architecture, so it is being deployed on %s instead.", target.Hostname)
}

// removeStrayCopy queues removal of project's container (and companions) on
// nodeID, which a superseded deploy just started, unless the deploy that
// superseded it targets that same node (it will replace the container).
func (s *JobService) removeStrayCopy(project *models.Project, dep *models.Deployment, nodeID string, now time.Time) {
	var newer models.Deployment
	if s.db.First(&newer, "id = ?", project.DeploymentID).Error == nil {
		if newer.NodeID == nodeID {
			return
		}
	} else if project.NodeID == nodeID {
		return // can't tell what superseded it; the project is recorded here, so keep it
	}
	stop := &models.Job{
		ID:         uuid.New().String(),
		NodeID:     nodeID,
		Type:       models.JobTypeFailoverStop,
		Status:     models.JobStatusPending,
		Command:    BuildRemoveProjectCommand(project),
		Scope:      models.AppScope(project.ID),
		MaxRetries: 2,
		CreatedAt:  now,
	}
	if err := s.db.Create(stop).Error; err != nil {
		log.Printf("⚠️ Failed to queue removal of stray %s copy on node %s: %v", project.Name, nodeID, err)
		return
	}
	log.Printf("🧹 Deploy %s of %s finished on %s after a newer deploy took over; removing that copy", dep.ID, project.Name, s.nodeName(nodeID))
}

func (s *JobService) nodeName(id string) string {
	var node models.Node
	if s.db.Select("hostname").First(&node, "id = ?", id).Error != nil {
		return "an unknown node"
	}
	return node.Hostname
}

func deployFields(dep *models.Deployment, node string) []notify.EventField {
	f := []notify.EventField{{Name: "Node", Value: node}}
	if dep.ImageName != "" {
		f = append(f, notify.EventField{Name: "Image", Value: dep.ImageName})
	}
	if dep.Trigger != "" {
		f = append(f, notify.EventField{Name: "Started by", Value: triggerLabel(dep.Trigger)})
	}
	if dep.Commit != "" {
		c := shortSHA(dep.Commit)
		if dep.CommitMsg != "" {
			c += " " + notify.Truncate(strings.SplitN(dep.CommitMsg, "\n", 2)[0], 80)
		}
		f = append(f, notify.EventField{Name: "Commit", Value: c})
	}
	return f
}

func triggerLabel(t string) string {
	switch t {
	case TriggerCI:
		return "a push (GitHub Actions)"
	case TriggerFailover:
		return "failover"
	case TriggerMigration:
		return "a move"
	case TriggerManual:
		return "the dashboard or API"
	}
	return t
}

func shortSHA(s string) string {
	if len(s) > 7 {
		return s[:7]
	}
	return s
}

// lastLines returns the last n lines of a job's logs that say something,
// skipping the summary the agent adds (exit code, duration, ...).
func lastLines(logs string, n int) string {
	var out []string
	lines := strings.Split(strings.TrimSpace(logs), "\n")
	for i := len(lines) - 1; i >= 0 && len(out) < n; i-- {
		l := strings.TrimSpace(lines[i])
		if isAgentSummaryLine(l) {
			continue
		}
		if l != "" {
			out = append([]string{notify.Truncate(l, 200)}, out...)
		}
	}
	return strings.Join(out, "\n")
}

func isAgentSummaryLine(l string) bool {
	if strings.Trim(l, "=") == "" {
		return true
	}
	for _, p := range []string{"Completed at:", "Exit Code:", "Duration:", "STDOUT:", "STDERR:"} {
		if strings.HasPrefix(l, p) {
			return true
		}
	}
	return false
}

func (s *JobService) routesChanged() {
	if s.onRoutesChanged != nil {
		go s.onRoutesChanged()
	}
}

// redactEnvironment hides env var values, which can hold registry tokens,
// from job API responses. Only the claiming node gets them in full.
func redactEnvironment(job *models.Job) {
	for i, e := range job.Environment {
		if k, _, ok := strings.Cut(e, "="); ok {
			job.Environment[i] = k + "=" + models.MaskedValue
		}
	}
	if job.Payload != nil {
		for i := range job.Payload.EnvVars {
			job.Payload.EnvVars[i].Value = models.MaskedValue
		}
	}
}

func (s *JobService) List(c *gin.Context) {
	page := c.DefaultQuery("page", "1")
	limit := c.DefaultQuery("limit", "20")

	pageInt, _ := strconv.Atoi(page)
	limitInt, _ := strconv.Atoi(limit)

	if pageInt < 1 {
		pageInt = 1
	}
	if limitInt < 1 {
		limitInt = 20
	}
	if limitInt > 100 {
		limitInt = 100
	}

	offset := (pageInt - 1) * limitInt

	var jobs []models.Job
	var total int64

	s.db.Model(&models.Job{}).Count(&total)
	s.db.Order("created_at DESC").Limit(limitInt).Offset(offset).Find(&jobs)
	for i := range jobs {
		redactEnvironment(&jobs[i])
	}

	c.JSON(http.StatusOK, gin.H{
		"data": jobs,
		"pagination": gin.H{
			"page":  pageInt,
			"limit": limitInt,
			"total": total,
			"pages": (total + int64(limitInt) - 1) / int64(limitInt),
		},
	})
}

func (s *JobService) Get(c *gin.Context) {
	id := c.Param("id")
	var job models.Job
	if err := s.db.First(&job, "id = ?", id).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "job not found"})
		return
	}
	redactEnvironment(&job)
	c.JSON(http.StatusOK, job)
}

func (s *JobService) GetLogs(c *gin.Context) {
	id := c.Param("id")
	var job models.Job
	if err := s.db.First(&job, "id = ?", id).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "job not found"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"logs": job.Logs})
}

func (s *JobService) Retry(c *gin.Context) {
	id := c.Param("id")
	var job models.Job
	if err := s.db.First(&job, "id = ?", id).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "job not found"})
		return
	}

	if job.Status != models.JobStatusFailed {
		c.JSON(http.StatusBadRequest, gin.H{"error": "only failed jobs can be retried"})
		return
	}

	newJob := &models.Job{
		ID:          uuid.New().String(),
		NodeID:      job.NodeID,
		Type:        job.Type,
		Status:      models.JobStatusPending,
		Command:     job.Command,
		Payload:     job.Payload,
		WorkingDir:  job.WorkingDir,
		Environment: job.Environment,
		Timeout:     job.Timeout,
		MaxRetries:  job.MaxRetries,
		Scope:       job.Scope,
		CreatedAt:   time.Now(),
	}

	if err := s.db.Create(newJob).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	redactEnvironment(newJob)
	c.JSON(http.StatusCreated, newJob)
}

// stuckJobAfter is how long a job may run without the node reporting back
// (or its own timeout, if longer) before it is marked failed. A node that
// restarts mid-job never reports it.
const stuckJobAfter = time.Hour

// StartStuckJobSweeper marks jobs that have been running for too long as
// failed, every minute.
func (s *JobService) StartStuckJobSweeper() {
	go func() {
		for {
			s.failStuckJobs(time.Now())
			s.cancelStaleInteractiveJobs(time.Now())
			s.moves.reconcileAll(time.Now())
			time.Sleep(time.Minute)
		}
	}()
}

// staleInteractiveAfter is how long a log or restart request may wait for its node before it is dropped.
// Someone is waiting on these for a minute at most, and running one that is a day old would restart an app
// or open a log stream nobody is watching.
const staleInteractiveAfter = 15 * time.Minute

// interactiveJob reports whether job is one the Hub makes for a person waiting at the dashboard or command
// line: a log stream, a container's logs or a container restart.
func interactiveJob(j *models.Job) bool {
	if j.Type == models.JobTypeLogsFollow {
		return true
	}
	return j.Type == models.JobTypeCommand &&
		(strings.HasPrefix(j.Command, "docker logs ") || strings.HasPrefix(j.Command, "docker restart "))
}

// cancelStaleInteractiveJobs cancels interactive jobs that have waited too long for their node to claim them.
func (s *JobService) cancelStaleInteractiveJobs(now time.Time) {
	var jobs []models.Job
	s.db.Where("status = ? AND type IN ? AND created_at < ?", models.JobStatusPending,
		[]string{models.JobTypeCommand, models.JobTypeLogsFollow}, now.Add(-staleInteractiveAfter)).Find(&jobs)
	for i := range jobs {
		j := &jobs[i]
		if !interactiveJob(j) {
			continue
		}
		j.Status = models.JobStatusCancelled
		j.Logs += fmt.Sprintf("\n\nThe node did not pick this job up within %s, so it was cancelled: nobody is waiting for it any more.", staleInteractiveAfter)
		j.CompletedAt = &now
		j.Environment = nil
		s.db.Save(j)
		log.Printf("⚠️ Job %s (%s) waited %s for its node; cancelled", j.ID, j.Type, now.Sub(j.CreatedAt).Round(time.Minute))
	}
}

// reconcileMovesNow runs the move pass that the sweeper runs every minute.
func (s *JobService) reconcileMovesNow() { s.moves.reconcileAll(time.Now()) }

func (s *JobService) failStuckJobs(now time.Time) {
	var jobs []models.Job
	s.db.Where("status = ? AND started_at < ?", models.JobStatusRunning, now.Add(-stuckJobAfter)).Find(&jobs)
	for i := range jobs {
		j := &jobs[i]
		if j.StartedAt == nil || now.Sub(*j.StartedAt) < time.Duration(j.Timeout)*time.Second {
			continue
		}
		j.Status = models.JobStatusFailed
		j.Logs += fmt.Sprintf("\n\nThe node never reported how this job ended (it started %s ago); marked failed.", now.Sub(*j.StartedAt).Round(time.Minute))
		j.CompletedAt = &now
		j.Environment = nil
		s.db.Save(j)
		log.Printf("⚠️ Job %s (%s) was running for %s without a result; marked failed", j.ID, j.Type, now.Sub(*j.StartedAt).Round(time.Minute))
		if j.Type == models.JobTypeDeploy {
			s.completeDeploy(j, now, nil, "")
		}
		s.moves.jobReported(j)
	}
}

// JobsInFlight counts the jobs a Hub restart would disturb: queued or running on an online node. Live log streams
// (someone watching, and they end by themselves) and jobs left running by an agent process that has since
// restarted don't count; neither do jobs for offline nodes, which can't move until their node is back.
func JobsInFlight(db *gorm.DB) int {
	var n int64
	db.Model(&models.Job{}).
		Joins("JOIN nodes ON nodes.id = jobs.node_id AND nodes.online AND nodes.deleted_at IS NULL").
		Where("jobs.type <> ?", models.JobTypeLogsFollow).
		Where("jobs.status = ? OR (jobs.status = ? AND (jobs.started_at IS NULL OR nodes.agent_started_at IS NULL OR jobs.started_at >= nodes.agent_started_at))",
			models.JobStatusPending, models.JobStatusRunning).
		Count(&n)
	return int(n)
}
