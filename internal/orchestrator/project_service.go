package orchestrator

import (
	"fmt"
	"log"
	"net/http"
	"reflect"
	"regexp"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/asdl/hub/internal/models"
)

type ProjectService struct {
	db       *gorm.DB
	deployer *Deployer
	// onRoutesChanged is called after a project's domain, port or node may
	// have changed, so nginx can be regenerated. Optional.
	onRoutesChanged func()
}

func NewProjectService(db *gorm.DB, deployer *Deployer) *ProjectService {
	return &ProjectService{db: db, deployer: deployer}
}

// SetRoutesChangedHook registers fn to run (in the background) after a
// project is created, updated or deleted.
func (s *ProjectService) SetRoutesChangedHook(fn func()) {
	s.onRoutesChanged = fn
}

func (s *ProjectService) routesChanged() {
	if s.onRoutesChanged != nil {
		go s.onRoutesChanged()
	}
}

// RepairInvalidPorts switches projects whose saved port mappings can't be
// used (such as "0000:8000") to automatic ports, so their next deploy works.
func (s *ProjectService) RepairInvalidPorts() {
	var projects []models.Project
	s.db.Find(&projects)
	for _, p := range projects {
		for _, m := range p.Ports {
			if _, _, err := models.ParsePortMapping(m); err != nil {
				log.Printf("🔧 Project %s had an invalid port mapping %q; switching it to automatic ports", p.Name, m)
				s.db.Model(&p).Select("ports", "auto_port").Updates(&models.Project{Ports: []string{}, AutoPort: true})
				break
			}
		}
	}
}

func (s *ProjectService) ListProjects(c *gin.Context) {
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

	var projects []models.Project
	var total int64

	s.db.Model(&models.Project{}).Count(&total)
	s.db.Order("name ASC").Limit(limitInt).Offset(offset).Find(&projects)

	c.JSON(http.StatusOK, gin.H{
		"data": projects,
		"pagination": gin.H{
			"page":  pageInt,
			"limit": limitInt,
			"total": total,
			"pages": (total + int64(limitInt) - 1) / int64(limitInt),
		},
	})
}

func (s *ProjectService) GetProject(c *gin.Context) {
	id := c.Param("id")
	var project models.Project
	if err := s.db.First(&project, "id = ?", id).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "project not found"})
		return
	}
	c.JSON(http.StatusOK, project)
}

func (s *ProjectService) GetProjectsByNode(c *gin.Context) {
	nodeID := c.Param("id")
	var projects []models.Project
	s.db.Where("node_id = ?", nodeID).Find(&projects)
	c.JSON(http.StatusOK, projects)
}

// routeTakenBy returns the name of another project already serving
// domain+path, or "" if it's free.
func (s *ProjectService) routeTakenBy(domain, path, exceptID string) string {
	if domain == "" {
		return ""
	}
	return routeTakenBy(s.db, domain, path, exceptID, "")
}

// routeTakenBy says who already serves domain+path, a project or a public
// plugin, ignoring the project exceptProject and the attachment
// exceptPlugin; "" if it's free.
func routeTakenBy(db *gorm.DB, domain, path, exceptProject, exceptPlugin string) string {
	if domain == "" {
		return ""
	}
	var other models.Project
	q := db.Where("domain = ? AND route_path = ?", domain, path)
	if exceptProject != "" {
		q = q.Where("id <> ?", exceptProject)
	}
	if q.First(&other).Error == nil {
		return other.Name
	}
	var pl models.ProjectPlugin
	q = db.Where("domain = ? AND route_path = ?", domain, path)
	if exceptPlugin != "" {
		q = q.Where("id <> ?", exceptPlugin)
	}
	if q.First(&pl).Error == nil {
		return "the " + pl.PluginID + " plugin"
	}
	return ""
}

func pathOrRoot(p string) string {
	if p == "" {
		return "/"
	}
	return p
}

var repoRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]*/[A-Za-z0-9._-]+$`)

func (s *ProjectService) CreateProject(c *gin.Context) {
	var req struct {
		Name        string          `json:"name" binding:"required"`
		Description string          `json:"description"`
		Domain      string          `json:"domain"`
		NodeID      string          `json:"node_id" binding:"required"`
		Image       string          `json:"image"`
		Ports       []string        `json:"ports"`
		EnvVars     []models.EnvVar `json:"env_vars"`
		Volumes     []string        `json:"volumes"`
		// Repository ("owner/repo") links GitHub Actions deploys from that
		// repo to this project instead of creating a new one.
		Repository string `json:"repository"`
		RoutePath  string `json:"route_path"`
	}

	if err := c.BindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if err := models.ValidateProjectConfig(req.Name, req.Domain, req.Ports, req.EnvVars); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if err := models.ValidateRoutePath(req.RoutePath); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if other := s.routeTakenBy(req.Domain, req.RoutePath, ""); other != "" {
		c.JSON(http.StatusConflict, gin.H{"error": fmt.Sprintf("%s%s is already served by %s", req.Domain, pathOrRoot(req.RoutePath), other)})
		return
	}
	if req.Repository != "" {
		if !repoRe.MatchString(req.Repository) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "repository must look like owner/repo"})
			return
		}
		var n int64
		s.db.Model(&models.Project{}).Where("repository = ?", req.Repository).Count(&n)
		if n > 0 {
			c.JSON(http.StatusConflict, gin.H{"error": "another project already uses " + req.Repository})
			return
		}
	}

	var node models.Node
	if err := s.db.First(&node, "id = ?", req.NodeID).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "node not found"})
		return
	}

	// Nothing runs yet: with an image the project is deployed to the chosen
	// node right away and becomes "running" (with that node) once it starts.
	// Without one, the node is where its first deploy (e.g. from CI) goes.
	status := "stopped"
	nodeID := node.ID
	if req.Image != "" {
		status = "deploying"
		nodeID = ""
	}
	project := &models.Project{
		ID:           uuid.New().String(),
		Name:         req.Name,
		Description:  req.Description,
		Domain:       req.Domain,
		Repository:   req.Repository,
		RoutePath:    req.RoutePath,
		NodeID:       nodeID,
		Status:       status,
		HealthStatus: "unknown",
		Image:        req.Image,
		Ports:        req.Ports,
		AutoPort:     len(req.Ports) == 0,
		EnvVars:      req.EnvVars,
		Volumes:      req.Volumes,
		LastDeployed: time.Now(),
		CreatedAt:    time.Now(),
	}

	if err := s.db.Create(project).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	if req.Image != "" {
		if _, _, err := s.deployer.Dispatch(project, &node, req.Image, DeployMeta{
			Trigger:    TriggerManual,
			Repository: project.Repository,
		}); err != nil {
			log.Printf("⚠️ Created %s but could not deploy it: %v", project.Name, err)
		}
	}
	c.JSON(http.StatusCreated, project)
}
func (s *ProjectService) UpdateProject(c *gin.Context) {
	id := c.Param("id")
	var req struct {
		Name        string `json:"name"`
		Description string `json:"description"`
		// nil keeps the current domain; "" removes it (the app is then only reachable on its node).
		Domain       *string         `json:"domain"`
		NodeID       string          `json:"node_id"`
		Image        string          `json:"image"`
		Ports        []string        `json:"ports"`
		EnvVars      []models.EnvVar `json:"env_vars"`
		Volumes      []string        `json:"volumes"`
		Status       string          `json:"status"`
		HealthStatus string          `json:"health_status"`
		// nil keeps the current path; "" serves the whole domain.
		RoutePath *string `json:"route_path"`
		// nil keeps the current setting.
		Pinned *bool `json:"pinned"`
		// nil keeps the current setting; true lets an image run emulated on a node of another architecture.
		Emulate *bool `json:"emulate"`
		// nil keeps the current platforms; a list replaces them, and an empty one makes them unknown again.
		Platforms *[]string `json:"platforms"`
	}

	if err := c.BindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	newDomain := ""
	if req.Domain != nil {
		newDomain = *req.Domain
	}
	if err := models.ValidateProjectConfig(req.Name, newDomain, req.Ports, req.EnvVars); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	var project models.Project
	if err := s.db.First(&project, "id = ?", id).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "project not found"})
		return
	}

	if req.Name != "" {
		project.Name = req.Name
	}
	if req.Description != "" {
		project.Description = req.Description
	}
	if req.Domain != nil {
		project.Domain = *req.Domain
	}
	if req.RoutePath != nil {
		if err := models.ValidateRoutePath(*req.RoutePath); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
			return
		}
		project.RoutePath = *req.RoutePath
	}
	if other := s.routeTakenBy(project.Domain, project.RoutePath, project.ID); other != "" {
		c.JSON(http.StatusConflict, gin.H{"error": fmt.Sprintf("%s%s is already served by %s", project.Domain, project.Path(), other)})
		return
	}
	// Picking another node moves the app there: the project keeps pointing
	// at its current node until the new container runs (JobService.Complete).
	var moveTo *models.Node
	if req.NodeID != "" && req.NodeID != project.NodeID {
		var node models.Node
		if err := s.db.First(&node, "id = ?", req.NodeID).Error; err != nil {
			c.JSON(http.StatusNotFound, gin.H{"error": "node not found"})
			return
		}
		if project.NodeID == "" || project.Image == "" {
			project.NodeID = node.ID // nothing running yet, so nothing to move
		} else if !node.Online {
			c.JSON(http.StatusConflict, gin.H{"error": "node " + node.Hostname + " is offline"})
			return
		} else if node.Maintenance {
			c.JSON(http.StatusConflict, gin.H{"error": "node " + node.Hostname + " is in maintenance"})
			return
		} else {
			moveTo = &node
		}
	}
	if req.Pinned != nil {
		project.Pinned = *req.Pinned
	}
	if req.Emulate != nil {
		project.Emulate = *req.Emulate
	}
	if req.Platforms != nil {
		project.Platforms = models.CleanPlatforms(*req.Platforms)
		project.IncompatibleNodes = nil
	}
	if moveTo != nil && !archAllowed(&project, moveTo) {
		c.JSON(http.StatusConflict, gin.H{"error": project.ArchMismatchMessage(moveTo)})
		return
	}
	if req.Image != "" {
		project.Image = req.Image
	}
	before := containerConfig(&project)
	if req.Ports != nil {
		// An empty list hands the port back to the hub to choose.
		project.Ports = req.Ports
		project.AutoPort = len(req.Ports) == 0
	}
	if req.EnvVars != nil {
		// Clients get values back masked; a masked value means "unchanged".
		project.EnvVars = models.MergeMasked(req.EnvVars, project.EnvVars)
	}
	if req.Volumes != nil {
		project.Volumes = req.Volumes
	}
	if req.Status != "" {
		project.Status = req.Status
	}
	if req.HealthStatus != "" {
		project.HealthStatus = req.HealthStatus
	}

	s.db.Save(&project)
	s.routesChanged()
	if moveTo != nil {
		if _, _, err := s.deployer.Dispatch(&project, moveTo, project.Image, DeployMeta{
			Trigger:    TriggerMigration,
			Repository: project.Repository,
		}); err != nil {
			log.Printf("⚠️ Could not move %s to %s: %v", project.Name, moveTo.Hostname, err)
		}
	} else if !reflect.DeepEqual(before, containerConfig(&project)) {
		// Containers only read their config at start, so apply it now.
		if _, err := s.redeploy(&project); err != nil {
			log.Printf("⚠️ Config of %s changed but it could not be redeployed yet: %v", project.Name, err)
		}
	}
	c.JSON(http.StatusOK, project)
}

// containerConfig is the part of a project a running container has baked in.
func containerConfig(p *models.Project) []interface{} {
	return []interface{}{
		append([]string{}, p.Ports...), p.AutoPort,
		append([]models.EnvVar{}, p.EnvVars...),
		append([]string{}, p.Volumes...),
	}
}

// Redeploy handles POST /projects/:id/redeploy: restart the project's current
// image on its node with its current config.
func (s *ProjectService) Redeploy(c *gin.Context) {
	var project models.Project
	if err := s.db.First(&project, "id = ?", c.Param("id")).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "project not found"})
		return
	}
	job, err := s.redeploy(&project)
	if err != nil {
		c.JSON(http.StatusConflict, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusAccepted, gin.H{"job_id": job.ID, "node_id": job.NodeID})
}

// RedeployProject restarts project with its current settings and plugins.
func (s *ProjectService) RedeployProject(project *models.Project) error {
	_, err := s.redeploy(project)
	return err
}

func (s *ProjectService) redeploy(project *models.Project) (*models.Job, error) {
	if project.Image == "" {
		return nil, fmt.Errorf("project has no image yet; deploy it from CI first")
	}
	return s.deployImage(project, project.Image, TriggerManual)
}

// deployImage starts image on the project's node (or the best online one when that node is unavailable).
func (s *ProjectService) deployImage(project *models.Project, image, trigger string) (*models.Job, error) {
	var node models.Node
	if err := s.db.Scopes(models.Available).First(&node, "id = ?", project.NodeID).Error; err != nil || !project.CanRunOn(&node) {
		var nodes []models.Node
		s.db.Scopes(models.Available).Order("health_score desc").Find(&nodes)
		found := false
		for i := range nodes {
			if project.CanRunOn(&nodes[i]) {
				node, found = nodes[i], true
				break
			}
		}
		if !found {
			if len(nodes) > 0 {
				return nil, fmt.Errorf("%s", NoCompatibleNodeMessage(project))
			}
			return nil, fmt.Errorf("no online node to run it on")
		}
	}
	job, _, err := s.deployer.Dispatch(project, &node, image, DeployMeta{
		Trigger:    trigger,
		Repository: project.Repository,
	})
	return job, err
}

func (s *ProjectService) UpdateProjectStatus(c *gin.Context) {
	id := c.Param("id")
	var req struct {
		Status       string `json:"status"`
		HealthStatus string `json:"health_status"`
		Uptime       int64  `json:"uptime"`
	}

	if err := c.BindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	var project models.Project
	if err := s.db.First(&project, "id = ?", id).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "project not found"})
		return
	}

	if req.Status != "" {
		project.Status = req.Status
	}
	if req.HealthStatus != "" {
		project.HealthStatus = req.HealthStatus
	}
	if req.Uptime > 0 {
		project.Uptime = req.Uptime
	}

	s.db.Save(&project)
	c.JSON(http.StatusOK, project)
}

// DeleteProject removes a project and its container. Deploys that haven't
// started yet are cancelled, and every node that may run a copy (its node,
// and the targets of deploys still pending or running) is told to remove it.
func (s *ProjectService) DeleteProject(c *gin.Context) {
	id := c.Param("id")
	var project models.Project
	if err := s.db.First(&project, "id = ?", id).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "project not found"})
		return
	}

	var jobIDs []string
	s.db.Model(&models.Deployment{}).Where("project_id = ?", id).Pluck("job_id", &jobIDs)
	nodes := map[string]bool{}
	if project.NodeID != "" {
		nodes[project.NodeID] = true
	}
	if len(jobIDs) > 0 {
		var active []models.Job
		s.db.Where("id IN ? AND status IN ?", jobIDs,
			[]string{models.JobStatusPending, models.JobStatusRunning}).Find(&active)
		for _, j := range active {
			nodes[j.NodeID] = true
		}
		s.db.Model(&models.Job{}).Where("id IN ? AND status = ?", jobIDs, models.JobStatusPending).
			Update("status", models.JobStatusCancelled)
	}

	s.db.Where("project_id = ?", id).Delete(&models.ProjectPlugin{})
	s.db.Where("project_id = ?", id).Delete(&models.PluginSnapshot{})
	if err := s.db.Delete(&project).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	for nodeID := range nodes {
		stop := &models.Job{
			ID:         uuid.New().String(),
			NodeID:     nodeID,
			Type:       models.JobTypeFailoverStop,
			Status:     models.JobStatusPending,
			Command:    BuildRemoveProjectCommand(&project),
			Scope:      models.AppScope(project.ID),
			MaxRetries: 2,
			CreatedAt:  time.Now(),
		}
		if err := s.db.Create(stop).Error; err != nil {
			log.Printf("⚠️ Deleted %s but could not queue removal of its container on node %s: %v", project.Name, nodeID, err)
		}
	}
	log.Printf("🗑️ Deleted project %s; removing its container from %d node(s)", project.Name, len(nodes))
	s.routesChanged()
	c.JSON(http.StatusOK, gin.H{"message": "project deleted"})
}
