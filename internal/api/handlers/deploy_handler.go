package handlers

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"gorm.io/gorm"

	githuboidc "github.com/asdl/hub/internal/github"
	"github.com/asdl/hub/internal/models"
	"github.com/asdl/hub/internal/orchestrator"
)

type DeployHandler struct {
	db       *gorm.DB
	verifier *githuboidc.OIDCVerifier
	deployer *orchestrator.Deployer
}

func NewDeployHandler(db *gorm.DB, hubAudience string, deployer *orchestrator.Deployer) *DeployHandler {
	return &DeployHandler{
		db:       db,
		verifier: githuboidc.NewOIDCVerifier(hubAudience),
		deployer: deployer,
	}
}

func (h *DeployHandler) Deploy(c *gin.Context) {
	var req models.DeployRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request body: " + err.Error()})
		return
	}
	req.Image = normalizeImage(req.Image)

	claims, err := h.verifier.Verify(req.OIDCToken)
	if err != nil {
		slog.Warn("OIDC verification failed",
			"error", err,
			"repository", extractRepoFromToken(req.OIDCToken),
		)
		c.JSON(http.StatusUnauthorized, gin.H{"error": "token verification failed"})
		return
	}

	slog.Info("OIDC token verified",
		"repository", claims.Repository,
		"sha", claims.SHA,
		"workflow", claims.Workflow,
	)

	// An allowed repo may only deploy its own package, so a compromised or
	// careless workflow can't run arbitrary images on the nodes.
	if !imageBelongsToRepo(req.Image, claims.Repository) {
		slog.Warn("image does not belong to repository", "repository", claims.Repository, "image", req.Image)
		c.JSON(http.StatusForbidden, gin.H{"error": fmt.Sprintf(
			"image %q must be ghcr.io/%s (or a path under it)", req.Image, strings.ToLower(claims.Repository))})
		return
	}

	environment, ok := authorizedEnvironment(claims.Environment, req.Environment)
	if !ok {
		c.JSON(http.StatusForbidden, gin.H{"error": environmentError(claims.Environment, req.Environment)})
		return
	}

	// Authorize
	var allowed models.AllowedRepo
	err = h.db.First(&allowed,
		"repository = ? AND environment = ? AND enabled = ?",
		claims.Repository, environment, true,
	).Error
	if err == gorm.ErrRecordNotFound {
		slog.Warn("repository not authorized",
			"repository", claims.Repository,
			"environment", environment,
		)
		c.JSON(http.StatusForbidden, gin.H{
			"error": fmt.Sprintf(
				"repository %q is not authorized for environment %q",
				claims.Repository, environment,
			),
		})
		return
	}
	if err != nil {
		slog.Error("failed to query allowed repos", "error", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "internal error"})
		return
	}

	// Find or create project
	project, err := h.findOrCreateProject(claims, req.Image)
	if err != nil {
		slog.Error("failed to find or create project", "error", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to resolve project"})
		return
	}

	node, err := h.targetNode(project)
	if err != nil {
		slog.Error("no available node", "error", err)
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "no available nodes"})
		return
	}

	deployment := &models.OIDCDeployment{
		ID:          uuid.New().String(),
		Repository:  claims.Repository,
		Environment: environment,
		ProjectID:   project.ID,
		NodeID:      node.ID,
		SHA:         claims.SHA,
		Ref:         claims.Ref,
		Workflow:    claims.Workflow,
		RunID:       claims.RunID,
		Image:       req.Image,
		Status:      "pending",
		CreatedAt:   time.Now(),
	}
	if err := h.db.Create(deployment).Error; err != nil {
		slog.Error("failed to record deployment", "error", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "internal error"})
		return
	}

	job, _, err := h.deployer.Dispatch(project, node, req.Image, orchestrator.DeployMeta{
		Trigger:    orchestrator.TriggerCI,
		Repository: claims.Repository,
		Branch:     claims.Ref,
		Commit:     claims.SHA,
	})
	if err != nil {
		h.markStatus(deployment.ID, "failed", err.Error())
		slog.Error("dispatch failed", "error", err, "node_id", node.ID)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to dispatch deployment"})
		return
	}
	h.db.Model(deployment).Update("job_id", job.ID)

	h.markStatus(deployment.ID, "dispatched", "")

	c.JSON(http.StatusAccepted, models.DeployResponse{
		DeploymentID: deployment.ID,
		ProjectID:    project.ID,
		NodeID:       node.ID,
		Status:       "dispatched",
	})
}

// environmentError says how to fix a deploy whose token carried no matching GitHub Actions environment. Both
// names come from the workflow itself, so echoing them reveals nothing.
func environmentError(claimed, requested string) string {
	fix := "the workflow's deploy job must declare `environment: production` (add it under the job in .github/workflows/*.yml)"
	if claimed == "" {
		return "the token carries no GitHub Actions environment; " + fix
	}
	return fmt.Sprintf("the token's environment is %q but the request asked for %q; %s", claimed, requested, fix)
}

func authorizedEnvironment(claimed, requested string) (string, bool) {
	return claimed, claimed != "" && (requested == "" || requested == claimed)
}

func (h *DeployHandler) findOrCreateProject(claims *githuboidc.OIDCClaims, image string) (*models.Project, error) {
	var project models.Project
	err := h.db.First(&project, "repository = ?", claims.Repository).Error
	if err == nil {
		// The project's image and last_deployed only change once the deploy
		// succeeds, so failover keeps using the last image that worked.
		return &project, nil
	}
	if err != gorm.ErrRecordNotFound {
		return nil, fmt.Errorf("project lookup failed: %w", err)
	}

	_, repoName, _ := splitRepo(claims.Repository)

	// NodeID stays empty until the first deploy job succeeds, at which point
	// JobService.Complete records the node the container actually runs on.
	project = models.Project{
		ID:           uuid.New().String(),
		Name:         strings.ToLower(repoName),
		Repository:   claims.Repository,
		Image:        image,
		AutoPort:     true,
		Status:       "deploying",
		HealthStatus: "unknown",
		LastDeployed: time.Now(),
		CreatedAt:    time.Now(),
		UpdatedAt:    time.Now(),
	}
	if err := h.db.Create(&project).Error; err != nil {
		if err2 := h.db.Where("repository = ?", claims.Repository).First(&project).Error; err2 != nil {
			return nil, fmt.Errorf("failed to create or fetch project: %w", err2)
		}
	}
	return &project, nil
}

// targetNode keeps a project on the node it already runs on while that node
// is online, so a redeploy replaces the container instead of starting a second
// copy elsewhere. New projects, and projects whose node is offline, go to the
// best available node.
func (h *DeployHandler) targetNode(project *models.Project) (*models.Node, error) {
	if project.NodeID != "" {
		var current models.Node
		if h.db.Scopes(models.Available).First(&current, "id = ?", project.NodeID).Error == nil && project.CanRunOn(&current) {
			return &current, nil
		}
	}
	return h.bestNode(project)
}

func (h *DeployHandler) bestNode(project *models.Project) (*models.Node, error) {
	if orchestrator.IsBalanced(h.db) {
		if n := orchestrator.BalancedNode(h.db, project); n != nil {
			return n, nil
		}
		return nil, fmt.Errorf("no online nodes available")
	}
	var masterSetting models.Setting
	if h.db.First(&masterSetting, "key = ?", "master_node_id").Error == nil && masterSetting.Value != "" {
		var master models.Node
		if h.db.Scopes(models.Available).First(&master, "id = ?", masterSetting.Value).Error == nil && project.CanRunOn(&master) {
			return &master, nil
		}
	}

	var nodes []models.Node
	h.db.Scopes(models.Available).Order("health_score desc").Find(&nodes)
	for i := range nodes {
		if project.CanRunOn(&nodes[i]) {
			return &nodes[i], nil
		}
	}
	if len(nodes) > 0 {
		return nil, fmt.Errorf("%s", orchestrator.NoCompatibleNodeMessage(project))
	}
	return nil, fmt.Errorf("no online nodes available")
}

func (h *DeployHandler) markStatus(id, status, errMsg string) {
	updates := map[string]interface{}{"status": status}
	if errMsg != "" {
		updates["error"] = errMsg
	}
	if err := h.db.Model(&models.OIDCDeployment{}).Where("id = ?", id).Updates(updates).Error; err != nil {
		slog.Warn("failed to update deployment status", "id", id, "status", status, "error", err)
	}
}

// ListDeployments handles GET /api/v1/deploy/history
func (h *DeployHandler) ListDeployments(c *gin.Context) {
	var deployments []models.OIDCDeployment
	if err := h.db.Order("created_at desc").Limit(100).Find(&deployments).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to fetch deployments"})
		return
	}
	c.JSON(http.StatusOK, deployments)
}

// ListAllowed handles GET /api/v1/deploy/allowed
func (h *DeployHandler) ListAllowed(c *gin.Context) {
	var allowed []models.AllowedRepo
	if err := h.db.Order("created_at desc").Find(&allowed).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to fetch allowed repos"})
		return
	}
	c.JSON(http.StatusOK, allowed)
}

// AddAllowed handles POST /api/v1/deploy/allowed
func (h *DeployHandler) AddAllowed(c *gin.Context) {
	var input struct {
		Repository  string `json:"repository" binding:"required"`
		Environment string `json:"environment"`
	}
	if err := c.ShouldBindJSON(&input); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	if !strings.Contains(input.Repository, "/") {
		c.JSON(http.StatusBadRequest, gin.H{"error": "repository must be in owner/repo format"})
		return
	}
	if input.Environment == "" {
		input.Environment = "production"
	}

	allowed := models.AllowedRepo{
		ID:          uuid.New().String(),
		Repository:  input.Repository,
		Environment: input.Environment,
		Enabled:     true,
		CreatedAt:   time.Now(),
		UpdatedAt:   time.Now(),
	}
	if err := h.db.Create(&allowed).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to create entry"})
		return
	}
	c.JSON(http.StatusCreated, allowed)
}

// RemoveAllowed handles DELETE /api/v1/deploy/allowed/:id
func (h *DeployHandler) RemoveAllowed(c *gin.Context) {
	id := c.Param("id")
	if err := h.db.Delete(&models.AllowedRepo{}, "id = ?", id).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to delete entry"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"deleted": true})
}

// ListGitHubTokens handles GET /api/v1/deploy/tokens
func (h *DeployHandler) ListGitHubTokens(c *gin.Context) {
	var tokens []models.GitHubToken
	if err := h.db.Order("created_at desc").Find(&tokens).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to fetch tokens"})
		return
	}
	// Mask token value
	for i := range tokens {
		tokens[i].Token = models.EncryptedString(models.MaskToken(string(tokens[i].Token)))
	}
	c.JSON(http.StatusOK, tokens)
}

// AddGitHubToken handles POST /api/v1/deploy/tokens
func (h *DeployHandler) AddGitHubToken(c *gin.Context) {
	var input struct {
		Label string `json:"label" binding:"required"`
		Token string `json:"token" binding:"required"`
	}
	if err := c.ShouldBindJSON(&input); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	t := models.GitHubToken{
		ID:        uuid.New().String(),
		Label:     input.Label,
		Token:     models.EncryptedString(input.Token),
		CreatedAt: time.Now(),
	}
	if err := h.db.Create(&t).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to save token"})
		return
	}
	// Return masked
	t.Token = models.EncryptedString(models.MaskToken(input.Token))
	c.JSON(http.StatusCreated, t)
}

// RemoveGitHubToken handles DELETE /api/v1/deploy/tokens/:id
func (h *DeployHandler) RemoveGitHubToken(c *gin.Context) {
	id := c.Param("id")
	if err := h.db.Delete(&models.GitHubToken{}, "id = ?", id).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to delete token"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"deleted": true})
}

// helper functions

func splitRepo(repo string) (owner, name string, err error) {
	for i, c := range repo {
		if c == '/' {
			return repo[:i], repo[i+1:], nil
		}
	}
	return "", "", fmt.Errorf("invalid repo format: %q", repo)
}

func splitJWT(token string) []string {
	var parts []string
	start := 0
	for i := 0; i < len(token); i++ {
		if token[i] == '.' {
			parts = append(parts, token[start:i])
			start = i + 1
		}
	}
	return append(parts, token[start:])
}

func extractRepoFromToken(rawToken string) string {
	parts := splitJWT(rawToken)
	if len(parts) != 3 {
		return "<unparseable>"
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return "<undecodable>"
	}
	var claims struct {
		Repository string `json:"repository"`
	}
	_ = json.Unmarshal(payload, &claims)
	return claims.Repository
}

// normalizes an image string by removing any SHA256 digest and keeping the last tag, defaulting to "latest" if no tag is found.
// imageBelongsToRepo reports whether image is repo's GHCR package
// (ghcr.io/owner/repo) or a package under it (ghcr.io/owner/repo/api),
// with any tag or digest.
func imageBelongsToRepo(image, repo string) bool {
	name := strings.ToLower(image)
	if at := strings.Index(name, "@"); at >= 0 {
		name = name[:at]
	}
	if colon := strings.LastIndex(name, ":"); colon > strings.LastIndex(name, "/") {
		name = name[:colon]
	}
	want := "ghcr.io/" + strings.ToLower(repo)
	return repo != "" && (name == want || strings.HasPrefix(name, want+"/"))
}

func normalizeImage(image string) string {
	if strings.Contains(image, "@") {
		return image
	}
	// Only strip an accidental second tag after the final path component;
	// a colon in the registry host denotes a port.
	slash := strings.LastIndex(image, "/")
	if colon := strings.Index(image[slash+1:], ":"); colon >= 0 {
		first := slash + 1 + colon
		if second := strings.Index(image[first+1:], ":"); second >= 0 {
			return image[:first+1+second]
		}
	}
	return image
}
