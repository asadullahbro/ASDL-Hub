package orchestrator

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os/exec"
	"regexp"
	"slices"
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

// NodeOpsService covers what an operator does to a node as a whole:
// maintenance mode, and looking at or restarting the containers on it.
type NodeOpsService struct {
	db       *gorm.DB
	deployer *Deployer
}

func NewNodeOpsService(db *gorm.DB, deployer *Deployer) *NodeOpsService {
	return &NodeOpsService{db: db, deployer: deployer}
}

// MaintenanceResult says what happened to each app on the node.
type MaintenanceResult struct {
	Node   models.Node `json:"node"`
	Moving []string    `json:"moving"` // apps being moved to another node
	Stays  []string    `json:"stays"`  // apps left in place: no other node
}

// SetMaintenance turns maintenance on or off. Turning it on moves every app
// on the node to the healthiest other available node: the new copy starts
// first and the old one is removed once it runs, so the apps stay up. Apps
// with nowhere to go stay where they are. Turning it off moves nothing back.
func (s *NodeOpsService) SetMaintenance(node *models.Node, on bool, by string) (*MaintenanceResult, error) {
	res := &MaintenanceResult{Moving: []string{}, Stays: []string{}}
	if changed := node.Maintenance != on; changed {
		defer func() { notifyMaintenance(node.Hostname, on, by, res) }()
		updates := map[string]interface{}{"maintenance": on, "maintenance_by": by, "maintenance_since": nil}
		if on {
			now := time.Now()
			updates["maintenance_since"] = &now
		} else {
			updates["maintenance_by"] = ""
		}
		if err := s.db.Model(node).Updates(updates).Error; err != nil {
			return nil, err
		}
		log.Printf("🔧 Node %s maintenance %s (by %s)", node.Hostname, map[bool]string{true: "on", false: "off"}[on], by)
	}
	s.db.First(node, "id = ?", node.ID)
	res.Node = *node
	if !on {
		return res, nil
	}

	var projects []models.Project
	s.db.Where("node_id = ? AND image <> ''", node.ID).Find(&projects)
	for i := range projects {
		p := &projects[i]
		if p.Pinned {
			res.Stays = append(res.Stays, p.Name)
			log.Printf("📌 %s stays on %s during maintenance: it is pinned to this node", p.Name, node.Hostname)
			continue
		}
		var others []models.Node
		s.db.Scopes(models.Available).Where("id <> ?", node.ID).Order("health_score desc").Find(&others)
		var target models.Node
		found := false
		for i := range others {
			if archAllowed(p, &others[i]) {
				target, found = others[i], true
				break
			}
		}
		if !found {
			res.Stays = append(res.Stays, p.Name)
			log.Printf("⚠️ %s stays on %s during maintenance: no other node available that can run its image", p.Name, node.Hostname)
			continue
		}
		if _, _, err := s.deployer.Dispatch(p, &target, p.Image, DeployMeta{
			Trigger:    TriggerMigration,
			Repository: p.Repository,
		}); err != nil {
			res.Stays = append(res.Stays, p.Name)
			log.Printf("⚠️ Could not move %s off %s: %v", p.Name, node.Hostname, err)
			continue
		}
		res.Moving = append(res.Moving, p.Name+" → "+target.Hostname)
	}
	return res, nil
}

func notifyMaintenance(node string, on bool, by string, res *MaintenanceResult) {
	ev := notify.Event{Type: notify.EventNodeMaintenance, Level: notify.LevelInfo, URL: notify.Link("/nodes"), Node: node}
	if !on {
		ev.Title = node + " is out of maintenance"
		ev.Message = node + " takes apps again."
	} else {
		ev.Title = node + " is in maintenance"
		ev.Message = node + " takes no new apps until maintenance is turned off."
		if len(res.Moving) > 0 {
			ev.Fields = append(ev.Fields, notify.EventField{Name: "Moving", Value: strings.Join(res.Moving, "\n")})
		}
		if len(res.Stays) > 0 {
			ev.Level = notify.LevelWarning
			ev.Fields = append(ev.Fields, notify.EventField{Name: "Stays (nowhere to go)", Value: strings.Join(res.Stays, ", ")})
		}
	}
	if by != "" {
		ev.Fields = append(ev.Fields, notify.EventField{Name: "By", Value: by})
	}
	notify.Send(ev)
}

// SetMaintenanceHandler handles PUT /nodes/:id/maintenance {"enabled": bool}
// from the dashboard.
func (s *NodeOpsService) SetMaintenanceHandler(c *gin.Context) {
	var node models.Node
	if err := s.db.First(&node, "id = ?", c.Param("id")).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "node not found"})
		return
	}
	by := "a user"
	if u, ok := c.Get("user"); ok {
		if user, ok := u.(*models.User); ok {
			by = user.Username
		}
	}
	s.setMaintenance(c, &node, by)
}

// SetMaintenanceFromNode handles POST /nodes/:id/maintenance on the mesh:
// the node's own agent, identified by its VPN address, asking for it. The :id
// segment is ignored (agents send "self"), so a node can only ever change its
// own maintenance mode.
func (s *NodeOpsService) SetMaintenanceFromNode(c *gin.Context) {
	node, err := nodes.NodeByAddress(s.db, c)
	if err != nil {
		c.JSON(http.StatusForbidden, gin.H{"error": "a node can only change its own maintenance mode"})
		return
	}
	s.setMaintenance(c, node, "the node itself")
}

func (s *NodeOpsService) setMaintenance(c *gin.Context, node *models.Node, by string) {
	var req struct {
		Enabled *bool `json:"enabled"`
	}
	if err := c.BindJSON(&req); err != nil || req.Enabled == nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": `send {"enabled": true|false}`})
		return
	}
	res, err := s.SetMaintenance(node, *req.Enabled, by)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, res)
}

var containerNameRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,127}$`)

// containerJob queues a shell command about one container on a node and
// returns the job; the dashboard follows it like any other job.
func (s *NodeOpsService) containerJob(c *gin.Context, command func(name string) string) {
	s.containerJobFor(c, models.JobTypeCommand, containerJobTimeout, command)
}

// containerJobTimeout is how long a one-off container command may run, in seconds.
const containerJobTimeout = 60

// followLogsTimeout is how long `logs -f` keeps following, in seconds: the agent stops the job then, so a CLI
// that was interrupted does not leave `docker logs --follow` running on the node for good.
const followLogsTimeout = 600

// followLogsCapability is what an agent reports when it can run a logs_follow job: it enforces job time
// limits and runs the stream beside its queue. An agent without it would wait on the stream forever and
// start no other job, so it is never sent one.
const followLogsCapability = "logs_follow"

func (s *NodeOpsService) containerJobFor(c *gin.Context, jobType string, timeout int, command func(name string) string) {
	name := c.Param("name")
	if !containerNameRe.MatchString(name) {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid container name"})
		return
	}
	var node models.Node
	if err := s.db.First(&node, "id = ?", c.Param("id")).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "node not found"})
		return
	}
	if !node.Online {
		c.JSON(http.StatusConflict, gin.H{"error": "node " + node.Hostname + " is offline"})
		return
	}
	job := models.Job{
		ID:         uuid.New().String(),
		NodeID:     node.ID,
		Type:       jobType,
		Status:     models.JobStatusPending,
		Command:    command(name),
		MaxRetries: 0,
		Timeout:    timeout,
		Scope:      containerScope(&node, name),
		CreatedAt:  time.Now(),
	}
	if err := s.db.Create(&job).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusAccepted, gin.H{"job_id": job.ID})
}

// containerScope is the Scope of a job on one container: its app's, when the agent reports which app the
// container belongs to, so the job never overlaps a deploy of that app.
func containerScope(node *models.Node, name string) string {
	for _, c := range node.Containers {
		if c.Name == name && c.ProjectID != "" {
			return models.AppScope(c.ProjectID)
		}
	}
	return "container:" + name
}

// ContainerLogs handles POST /nodes/:id/containers/:name/logs?lines=N[&follow=1]. With follow, the job keeps
// running and its output streams to whoever watches the job (GET /jobs/:id/stream) until it times out.
func (s *NodeOpsService) ContainerLogs(c *gin.Context) {
	lines, err := strconv.Atoi(c.DefaultQuery("lines", "200"))
	if err != nil || lines < 1 || lines > 2000 {
		lines = 200
	}
	if f := c.Query("follow"); f == "1" || f == "true" {
		var node models.Node
		if s.db.First(&node, "id = ?", c.Param("id")).Error == nil && !slices.Contains(node.Capabilities, followLogsCapability) {
			c.JSON(http.StatusConflict, gin.H{"error": "the agent on " + node.Hostname + " is too old to follow logs (it would get stuck on the stream); update its agent, then try again, or drop -f for the latest lines"})
			return
		}
		s.containerJobFor(c, models.JobTypeLogsFollow, followLogsTimeout, func(name string) string {
			return fmt.Sprintf("docker logs --follow --tail %d --timestamps %s 2>&1", lines, shellQuote(name))
		})
		return
	}
	s.containerJob(c, func(name string) string {
		return fmt.Sprintf("docker logs --tail %d --timestamps %s 2>&1", lines, shellQuote(name))
	})
}

// RestartContainer handles POST /nodes/:id/containers/:name/restart.
func (s *NodeOpsService) RestartContainer(c *gin.Context) {
	s.containerJob(c, func(name string) string {
		return fmt.Sprintf("docker restart %s", shellQuote(name))
	})
}

// Connection handles GET /nodes/:id/connection: how the Hub last heard from
// the node, over the API and over WireGuard.
func (s *NodeOpsService) Connection(c *gin.Context) {
	var node models.Node
	if err := s.db.First(&node, "id = ?", c.Param("id")).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "node not found"})
		return
	}
	resp := gin.H{
		"online":         node.Online,
		"last_heartbeat": node.LastHeartbeat,
		"ping_latency":   node.PingLatency,
		"agent_version":  node.AgentVersion,
	}
	if hs, err := wireGuardHandshakes(); err != nil {
		resp["wg_error"] = err.Error()
	} else if t, ok := hs[node.VPNIP]; ok {
		resp["wg_handshake"] = t
	}
	if node.Online {
		resp["ssh_port"], resp["ssh_error"] = s.terminalReachable(node)
	}
	c.JSON(http.StatusOK, resp)
}

// terminalReachable checks the Hub can open the node's web terminal: the
// node needs the SSH key from enrollment and an SSH server answering on its
// VPN address. Returns the port and why it can't connect ("" if it can).
func (s *NodeOpsService) terminalReachable(node models.Node) (int, string) {
	var key models.NodeSSHKey
	if err := s.db.Where("node_id = ?", node.ID).First(&key).Error; err != nil {
		return 0, "no SSH key for this node"
	}
	port := key.SSHPort
	if port == 0 {
		port = 22
	}
	conn, err := net.DialTimeout("tcp", net.JoinHostPort(node.VPNIP, strconv.Itoa(port)), 3*time.Second)
	if err != nil {
		var opErr *net.OpError
		if errors.As(err, &opErr) && opErr.Timeout() {
			return port, "SSH port doesn't answer (timed out)"
		}
		if strings.Contains(err.Error(), "refused") {
			return port, "no SSH server listening (connection refused)"
		}
		return port, err.Error()
	}
	conn.Close()
	return port, ""
}

// wireGuardHandshakes maps each peer's VPN address to its last handshake,
// from `wg show <iface> dump` on the Hub.
func wireGuardHandshakes() (map[string]time.Time, error) {
	out, err := exec.Command("sudo", "-n", "wg", "show", nodes.WireGuardInterface, "dump").Output()
	if err != nil {
		if out, err = exec.Command("wg", "show", nodes.WireGuardInterface, "dump").Output(); err != nil {
			return nil, fmt.Errorf("can't read WireGuard status: %v", err)
		}
	}
	return parseWGDump(out), nil
}

// parseWGDump reads peer lines of `wg show <iface> dump`: public key, preshared
// key, endpoint, allowed IPs, latest handshake (unix seconds), rx, tx, keepalive.
// The first line describes the interface itself and has fewer fields.
func parseWGDump(out []byte) map[string]time.Time {
	res := map[string]time.Time{}
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		f := strings.Split(sc.Text(), "\t")
		if len(f) < 8 {
			continue
		}
		secs, err := strconv.ParseInt(f[4], 10, 64)
		if err != nil || secs == 0 {
			continue
		}
		for _, cidr := range strings.Split(f[3], ",") {
			ip := strings.TrimSuffix(strings.TrimSpace(cidr), "/32")
			res[ip] = time.Unix(secs, 0)
		}
	}
	return res
}

// SetParallelJobs handles PUT /nodes/:id/parallel-jobs {"parallel_jobs": N}: how many jobs the node may run at
// once (1 runs them one after another), between 1 and models.MaxParallelJobs. 0 goes back to the recommendation
// for the node's hardware.
func (s *NodeOpsService) SetParallelJobs(c *gin.Context) {
	var req struct {
		ParallelJobs *int `json:"parallel_jobs"`
	}
	if err := c.BindJSON(&req); err != nil || req.ParallelJobs == nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": `send {"parallel_jobs": N}`})
		return
	}
	n := *req.ParallelJobs
	if n < 0 || n > models.MaxParallelJobs {
		c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("parallel_jobs must be between 1 and %d (0 for the recommendation)", models.MaxParallelJobs)})
		return
	}
	var node models.Node
	if err := s.db.First(&node, "id = ?", c.Param("id")).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "node not found"})
		return
	}
	if n == 0 {
		n = node.RecommendedParallelJobs
	}
	if err := s.db.Model(&node).Update("parallel_jobs", n).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	node.ParallelJobs = n
	log.Printf("⚙️ %s may now run %d job(s) at once", node.Hostname, n)
	c.JSON(http.StatusOK, gin.H{
		"parallel_jobs":             n,
		"recommended_parallel_jobs": node.RecommendedParallelJobs,
		"agent_supports_parallel":   node.SupportsParallelJobs(),
		"job_limit":                 node.JobLimit(),
	})
}
