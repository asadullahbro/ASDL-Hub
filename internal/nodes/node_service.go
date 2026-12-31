package nodes

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/asdl/hub/internal/notify"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/asdl/hub/internal/models"
)

type NodeService struct {
	db *gorm.DB

	// removing holds the IDs of nodes being removed, so the sweeper doesn't report them offline.
	removing sync.Map

	uninstallWait, uninstallPoll, uninstallSettle time.Duration // see agent_uninstall.go; tests shorten them
}

func NewNodeService(db *gorm.DB) *NodeService {
	return &NodeService{db: db, uninstallWait: uninstallWait, uninstallPoll: uninstallPoll, uninstallSettle: uninstallSettle}
}

// NodeByAddress finds the node a mesh request came from, by the address of
// the connection. WireGuard ties each address to one node (every peer is
// limited to its own /32), so the address is the node's identity; nothing the
// node sends takes part, such as an ID in the URL or query. The address comes
// from the VPNOnly middleware, so this is only for routes behind it.
func NodeByAddress(db *gorm.DB, c *gin.Context) (*models.Node, error) {
	ip, _ := c.Get("vpn_ip")
	addr, _ := ip.(string)
	if addr == "" {
		return nil, gorm.ErrRecordNotFound
	}
	var node models.Node
	if err := db.First(&node, "vpn_ip = ?", addr).Error; err != nil {
		return nil, err
	}
	return &node, nil
}

func (s *NodeService) Register(c *gin.Context) {
	var req struct {
		Hostname     string   `json:"hostname"`
		VPNIP        string   `json:"vpn_ip"`
		OS           string   `json:"os"`
		Architecture string   `json:"architecture"`
		CPU          int      `json:"cpu"`
		MemoryTotal  int64    `json:"memory_total"`
		DiskTotal    int64    `json:"disk_total"`
		Capabilities []string `json:"capabilities"`
	}

	if err := c.BindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	log.Printf("Register request: hostname=%s, vpn_ip=%s", req.Hostname, req.VPNIP)

	vpnIP := req.VPNIP
	if vpnIP == "" {
		if ip, exists := c.Get("vpn_ip"); exists {
			vpnIP = ip.(string)
		}
	}
	if vpnIP == "" {
		vpnIP = c.ClientIP()
	}

	if vpnIP == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "vpn_ip not found"})
		return
	}

	log.Printf("Using VPN IP: %s", vpnIP)

	var node models.Node
	err := s.db.Where("vpn_ip = ?", vpnIP).First(&node).Error

	if err == nil {
		node.Hostname = req.Hostname
		node.OS = req.OS
		node.Architecture = req.Architecture
		node.CPU = req.CPU
		node.MemoryTotal = req.MemoryTotal
		node.DiskTotal = req.DiskTotal
		node.Capabilities = req.Capabilities
		started := time.Now()
		node.AgentStartedAt = &started
		node.GoingAwayAt = nil
		if node.ParallelJobs == 0 {
			node.ParallelJobs = models.RecommendedParallelJobs(node.CPU, node.MemoryTotal)
		}
		if !node.Online {
			notifyNodeOnline(&node)
			closeOutage(s.db, node.ID, time.Now(), -1)
		}
		node.Online = true
		node.LastHeartbeat = time.Now()

		s.db.Save(&node)
		c.JSON(http.StatusOK, node)
		return
	}

	node = models.Node{
		ID:            uuid.New().String(),
		Hostname:      req.Hostname,
		VPNIP:         vpnIP,
		OS:            req.OS,
		Architecture:  req.Architecture,
		CPU:           req.CPU,
		MemoryTotal:   req.MemoryTotal,
		DiskTotal:     req.DiskTotal,
		Online:        true,
		Capabilities:  req.Capabilities,
		LastHeartbeat: time.Now(),
		// Sized to the hardware at enrollment; it can be changed on the node's page.
		ParallelJobs:   models.RecommendedParallelJobs(req.CPU, req.MemoryTotal),
		AgentStartedAt: func() *time.Time { t := time.Now(); return &t }(),
	}

	s.db.Create(&node)
	log.Printf("Node registered: %s with ID: %s, VPN IP: %s", node.Hostname, node.ID, node.VPNIP)
	c.JSON(http.StatusCreated, node)
}

// Heartbeat handles POST /nodes/:id/heartbeat. The node is whoever's address
// the request came from; the :id segment is ignored (agents send "self"), so
// a node can never report as another node.
func (s *NodeService) Heartbeat(c *gin.Context) {
	var req struct {
		CPUPercent  float64 `json:"cpu_percent"`
		MemoryUsed  int64   `json:"memory_used"`
		DiskUsed    int64   `json:"disk_used"`
		Uptime      int64   `json:"uptime"`
		LoadAvg1    float64 `json:"load_avg_1"`
		LoadAvg5    float64 `json:"load_avg_5"`
		LoadAvg15   float64 `json:"load_avg_15"`
		PingLatency float64 `json:"ping_latency"`
		WiFiSignal  int     `json:"wifi_signal"`
		// Sent by agents from 2026-09-27 on; nil from older ones.
		AgentVersion string                 `json:"agent_version"`
		Architecture string                 `json:"architecture"`
		Containers   []models.NodeContainer `json:"containers"`
		// Sent by agents from v2026.12 on.
		Resources *models.NodeResources `json:"resources"`
	}

	if err := c.BindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}

	found, err := NodeByAddress(s.db, c)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "node not found"})
		return
	}
	node := *found

	if !node.Online {
		notifyNodeOnline(&node)
		closeOutage(s.db, node.ID, time.Now(), req.Uptime)
	}
	node.Online = true
	node.LastHeartbeat = time.Now()
	if a := models.NormalizeArch(req.Architecture); a != "" {
		node.Architecture = a
	}
	node.Uptime = req.Uptime
	node.MemoryUsed = req.MemoryUsed
	node.DiskUsed = req.DiskUsed
	node.LoadAvg1 = req.LoadAvg1
	node.LoadAvg5 = req.LoadAvg5
	node.LoadAvg15 = req.LoadAvg15
	node.PingLatency = req.PingLatency
	node.WiFiSignal = req.WiFiSignal
	if req.AgentVersion != "" {
		node.AgentVersion = req.AgentVersion
	}
	if req.Containers != nil {
		node.Containers = req.Containers
	}
	if req.Resources != nil {
		req.Resources.At = time.Now()
		node.Resources = req.Resources
	}

	// Recalculate health score
	healthScore := s.calculateHealthScore(&node)
	node.HealthScore = healthScore
	node.LastCheck = time.Now()

	// Not Save: that would bring back a node removed since it was read above, and end maintenance started since.
	if res := s.db.Select("*").Omit("maintenance", "maintenance_since", "maintenance_by").Updates(&node); res.Error == nil && res.RowsAffected == 0 {
		c.JSON(http.StatusNotFound, gin.H{"error": "node not found"})
		return
	}

	heartbeat := models.Heartbeat{
		NodeID:      node.ID,
		CPUPercent:  req.CPUPercent,
		MemoryUsed:  req.MemoryUsed,
		MemoryTotal: node.MemoryTotal,
		DiskUsed:    req.DiskUsed,
		DiskTotal:   node.DiskTotal,
		LoadAvg1:    req.LoadAvg1,
		LoadAvg5:    req.LoadAvg5,
		LoadAvg15:   req.LoadAvg15,
		Uptime:      req.Uptime,
		Timestamp:   time.Now(),
	}
	recordHeartbeat(s.db, &heartbeat)
	recordSample(s.db, &node, req.CPUPercent, heartbeat.Timestamp)

	// The agent shows maintenance mode on its own dashboard.
	c.JSON(http.StatusOK, gin.H{"status": "ok", "maintenance": node.Maintenance, "wireguard_endpoint": WireGuardHubEndpoint})
}

func (s *NodeService) List(c *gin.Context) {
	var nodes []models.Node
	s.db.Order("online DESC, vpn_ip ASC").Find(&nodes)
	c.JSON(http.StatusOK, nodes)
}

func (s *NodeService) Get(c *gin.Context) {
	id := c.Param("id")
	var node models.Node
	if err := s.db.First(&node, "id = ?", id).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "node not found"})
		return
	}
	c.JSON(http.StatusOK, node)
}

func (s *NodeService) GetNodeDetails(c *gin.Context) {
	id := c.Param("id")
	var node models.Node
	if err := s.db.First(&node, "id = ?", id).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "node not found"})
		return
	}

	var projects []models.Project
	s.db.Where("node_id = ?", id).Find(&projects)

	// Containers are what the node's agent last reported.
	containers := node.Containers
	if containers == nil {
		containers = []models.NodeContainer{}
	}

	healthScore := s.calculateHealthScore(&node)

	now := time.Now()
	since := OutageTrackingSince(s.db, now)

	c.JSON(http.StatusOK, gin.H{
		"node":            node,
		"projects":        projects,
		"containers":      containers,
		"project_count":   len(projects),
		"container_count": len(containers),
		"health_score":    healthScore,
		"uptime":          s.uptimeFor(&node, now, since),
		"outages":         s.recentOutages(node.ID, 20),
		"tracked_since":   since,
	})
}

// calculateHealthScore computes a weighted 0-100 health score for a node based on
// heartbeat freshness, memory, disk, CPU load, ping latency, WiFi signal, and
// recent failure count. It also stores a per-component breakdown as JSON on
// node.HealthDetails (mutates the passed-in node; caller must persist via db.Save
// if the breakdown needs to survive beyond the current request).
func (s *NodeService) calculateHealthScore(node *models.Node) int {
	score := 100
	details := map[string]interface{}{
		"cpu_score":       100,
		"memory_score":    100,
		"disk_score":      100,
		"load_score":      100,
		"ping_score":      100,
		"wifi_score":      100,
		"heartbeat_score": 100,
	}

	// 1. Heartbeat freshness (20% weight)
	if time.Since(node.LastHeartbeat) > 30*time.Second {
		details["heartbeat_score"] = 80
		score -= 10
	}
	if time.Since(node.LastHeartbeat) > 60*time.Second {
		details["heartbeat_score"] = 50
		score -= 20
	}
	if time.Since(node.LastHeartbeat) > 120*time.Second {
		details["heartbeat_score"] = 0
		score -= 30
	}

	// 2. Memory usage (20% weight)
	if node.MemoryTotal > 0 {
		memPercent := float64(node.MemoryUsed) / float64(node.MemoryTotal) * 100
		if memPercent > 95 {
			details["memory_score"] = 10
			score -= 30
		} else if memPercent > 85 {
			details["memory_score"] = 40
			score -= 20
		} else if memPercent > 75 {
			details["memory_score"] = 70
			score -= 10
		} else if memPercent > 60 {
			details["memory_score"] = 85
			score -= 5
		} else {
			details["memory_score"] = 100
		}
	}

	// 3. Disk usage (10% weight)
	if node.DiskTotal > 0 {
		diskPercent := float64(node.DiskUsed) / float64(node.DiskTotal) * 100
		if diskPercent > 95 {
			details["disk_score"] = 20
			score -= 15
		} else if diskPercent > 85 {
			details["disk_score"] = 50
			score -= 10
		} else if diskPercent > 75 {
			details["disk_score"] = 75
			score -= 5
		} else {
			details["disk_score"] = 100
		}
	}

	// 4. CPU Load (15% weight)
	if node.LoadAvg1 > float64(node.CPU) {
		details["load_score"] = 30
		score -= 20
	} else if node.LoadAvg1 > float64(node.CPU)*0.8 {
		details["load_score"] = 60
		score -= 10
	} else if node.LoadAvg1 > float64(node.CPU)*0.6 {
		details["load_score"] = 80
		score -= 5
	} else {
		details["load_score"] = 100
	}

	// 5. Ping Latency (15% weight)
	if node.PingLatency > 0 {
		if node.PingLatency > 100 {
			details["ping_score"] = 20
			score -= 20
		} else if node.PingLatency > 50 {
			details["ping_score"] = 60
			score -= 10
		} else if node.PingLatency > 20 {
			details["ping_score"] = 80
			score -= 5
		} else {
			details["ping_score"] = 100
		}
	}

	// 6. WiFi Signal (10% weight)
	if node.WiFiSignal > 0 {
		if node.WiFiSignal < 30 {
			details["wifi_score"] = 20
			score -= 15
		} else if node.WiFiSignal < 50 {
			details["wifi_score"] = 50
			score -= 10
		} else if node.WiFiSignal < 70 {
			details["wifi_score"] = 75
			score -= 5
		} else {
			details["wifi_score"] = 100
		}
	}

	// 7. Failure count penalty
	if node.FailureCount > 5 {
		score -= 20
	} else if node.FailureCount > 3 {
		score -= 10
	} else if node.FailureCount > 1 {
		score -= 5
	}

	// 8. Online status
	if !node.Online {
		score = 0
		details["online"] = false
	}

	// Clamp score
	if score < 0 {
		score = 0
	}
	if score > 100 {
		score = 100
	}

	// Save details as JSON
	detailsJSON, _ := json.Marshal(details)
	node.HealthDetails = string(detailsJSON)

	return score
}

func (s *NodeService) GetNodeHealth(c *gin.Context) {
	id := c.Param("id")

	var node models.Node
	if err := s.db.First(&node, "id = ?", id).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "node not found"})
		return
	}

	healthScore := s.calculateHealthScore(&node)

	var healthDetails map[string]interface{}
	if node.HealthDetails != "" {
		if err := json.Unmarshal([]byte(node.HealthDetails), &healthDetails); err != nil {
			healthDetails = map[string]interface{}{}
		}
	} else {
		healthDetails = map[string]interface{}{}
	}

	var memoryPercent float64
	if node.MemoryTotal > 0 {
		memoryPercent = float64(node.MemoryUsed) / float64(node.MemoryTotal) * 100
	}

	c.JSON(http.StatusOK, gin.H{
		"node_id":        node.ID,
		"hostname":       node.Hostname,
		"status":         node.Status,
		"health_score":   healthScore,
		"health_details": healthDetails,
		"online":         node.Online,
		"last_heartbeat": node.LastHeartbeat,
		"memory_used":    node.MemoryUsed,
		"memory_total":   node.MemoryTotal,
		"memory_percent": memoryPercent,
		"load_avg":       node.LoadAvg1,
		"ping_latency":   node.PingLatency,
		"wifi_signal":    node.WiFiSignal,
	})
}

func (s *NodeService) CheckAllNodesHealth(c *gin.Context) {
	var nodes []models.Node
	s.db.Find(&nodes)

	results := []gin.H{}
	for _, node := range nodes {
		healthScore := s.calculateHealthScore(&node)
		results = append(results, gin.H{
			"node_id":      node.ID,
			"hostname":     node.Hostname,
			"status":       node.Status,
			"health_score": healthScore,
			"online":       node.Online,
		})
	}

	c.JSON(http.StatusOK, gin.H{
		"nodes": results,
		"total": len(results),
	})
}

func notifyNodeOnline(node *models.Node) {
	msg := node.Hostname + " is sending heartbeats again."
	if !node.LastHeartbeat.IsZero() {
		msg = fmt.Sprintf("%s is sending heartbeats again, after %s offline.", node.Hostname, time.Since(node.LastHeartbeat).Round(time.Second))
	}
	notify.Send(notify.Event{
		Type: notify.EventNodeOnline, Level: notify.LevelSuccess,
		Title: node.Hostname + " is back online", Message: msg,
		URL: notify.Link("/nodes"), Node: node.Hostname,
	})
}

// After the Hub starts, nodes get this long to send a heartbeat before any
// is judged offline. An update or restart leaves every node's last heartbeat
// older than the sweeper's limit, and without this the first sweep would mark
// them all offline, alert about it, and start failing their apps over.
const OfflineGrace = 2 * time.Minute

// A node that has sent nothing for this long is offline. Agents send a
// heartbeat every 30s, so this is three missed ones.
const HeartbeatTimeout = 90 * time.Second

func (s *NodeService) StartOfflineSweeper() {
	started := time.Now()
	openOutagesForOfflineNodes(s.db)
	s.cancelLeftoverUninstalls()
	go func() {
		ticker := time.NewTicker(15 * time.Second)
		for now := range ticker.C {
			s.sweepOffline(now, started)
		}
	}()
}

// sweepOffline marks online nodes that have missed their heartbeats as
// offline. It does nothing until offlineGrace has passed since started.
func (s *NodeService) sweepOffline(now, started time.Time) {
	closeOutagesOfOnlineNodes(s.db)
	if now.Sub(started) < OfflineGrace {
		return
	}
	var nodes []models.Node
	s.db.Where("online = ?", true).Find(&nodes)

	for _, node := range nodes {
		if _, removing := s.removing.Load(node.ID); removing {
			continue
		}
		if now.Sub(node.LastHeartbeat) > HeartbeatTimeout {
			if res := s.db.Model(&node).Update("online", false); res.Error == nil && res.RowsAffected == 0 {
				continue // removed meanwhile
			}
			openOutage(s.db, &node)
			log.Printf("🔴 Node %s marked offline (last heartbeat: %v)", node.Hostname, node.LastHeartbeat)
			msg := fmt.Sprintf("No heartbeat from %s for %s. Its apps move to other nodes if they stop answering.", node.Hostname, now.Sub(node.LastHeartbeat).Round(time.Second))
			if wentAwayOnPurpose(&node) {
				msg = fmt.Sprintf("%s's agent was stopped on purpose (or the machine shut down cleanly). Its apps move to other nodes if they stop answering; this outage doesn't count against the node.", node.Hostname)
			}
			notify.Send(notify.Event{
				Type: notify.EventNodeOffline, Level: notify.LevelError,
				Title:   node.Hostname + " is offline",
				Message: msg,
				Fields:  []notify.EventField{{Name: "Address", Value: node.VPNIP}},
				URL:     notify.Link("/nodes"), Node: node.Hostname,
			})
		}
	}
}

// Remove handles DELETE /nodes/:id: forgets a node for good. Its WireGuard
// peers are removed (so an agent still running there is cut off), and so is
// everything it needs to be a node: SSH keys, enrollment token, containers,
// heartbeat and waiting jobs. Its history stays until someone deletes it or
// gives it to the machine added again (see removed_nodes.go). A node that
// still runs apps can't be removed; move them first. With ?uninstall=true an online node's agent is first asked to
// uninstall itself; the node is removed whether that works or not.
func (s *NodeService) Remove(c *gin.Context, removePeers func(publicKey, vpnIP string) error) {
	var node models.Node
	if err := s.db.First(&node, "id = ?", c.Param("id")).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "node not found"})
		return
	}
	if _, busy := s.removing.LoadOrStore(node.ID, true); busy {
		c.JSON(http.StatusConflict, gin.H{"error": node.Hostname + " is already being removed"})
		return
	}
	defer s.removing.Delete(node.ID)

	refuse := func(why string, apps []string) {
		c.JSON(http.StatusConflict, gin.H{"error": why, "apps": apps})
	}
	stillRuns := func(apps []string) string {
		return fmt.Sprintf("%s still runs %s; move them to another node first", node.Hostname, strings.Join(apps, ", "))
	}
	if apps := s.appsOn(node.ID); len(apps) > 0 {
		refuse(stillRuns(apps), apps)
		return
	}

	uninstalled, note := false, "The agent is still on the machine."+uninstallByHand
	if c.Query("uninstall") == "true" && !node.Online {
		note = node.Hostname + " is offline, so its agent could not be uninstalled." + uninstallByHand
	} else if c.Query("uninstall") == "true" {
		// The Hub's server gives every response 15 seconds; this one waits for the agent first.
		_ = http.NewResponseController(c.Writer).SetWriteDeadline(time.Now().Add(s.uninstallWait + s.uninstallSettle + 15*time.Second))

		// No new apps from here on. Then look again, also for apps on their way here.
		takesAppsAgain := func() {
			if !node.Maintenance { // as it was before the removal
				s.setRemovalMaintenance(&node, false)
			}
		}
		if !node.Maintenance {
			if err := s.setRemovalMaintenance(&node, true); err != nil {
				c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
				return
			}
		}
		arriving := func() bool {
			apps := s.appsArrivingOn(node.ID)
			if len(apps) > 0 {
				takesAppsAgain()
				refuse(fmt.Sprintf("%s is being deployed to %s; wait for that, then move it to another node", strings.Join(apps, ", "), node.Hostname), apps)
			}
			return len(apps) > 0
		}
		if arriving() {
			return
		}

		uninstalled, note = s.uninstallAgent(&node)

		// An app can still have been put here by hand meanwhile.
		if apps := s.appsOn(node.ID); len(apps) > 0 {
			why := stillRuns(apps)
			if uninstalled {
				why += ". Its agent is already uninstalled, so the node goes offline"
			} else {
				takesAppsAgain()
			}
			refuse(why, apps)
			return
		}
		// With the agent gone such a deploy never starts, and the app stays where it was.
		if !uninstalled && arriving() {
			return
		}
	}

	var peer models.WireGuardPeer
	s.db.Where("node_id = ?", node.ID).First(&peer)
	if removePeers != nil {
		if err := removePeers(peer.PublicKey, node.VPNIP); err != nil {
			log.Printf("⚠️ Removing node %s: WireGuard peer: %v", node.Hostname, err)
		}
	}
	s.db.Delete(&models.WireGuardPeer{}, "node_id = ?", node.ID)
	s.db.Delete(&models.NodeSSHKey{}, "node_id = ?", node.ID)
	s.db.Delete(&models.EnrollmentToken{}, "used_by = ?", node.ID)
	s.db.Unscoped().Delete(&models.Container{}, "node_id = ?", node.ID)
	s.db.Delete(&models.Heartbeat{}, "node_id = ?", node.ID)
	// Finished jobs, outages and graphs stay, for when the machine is added again (see removed_nodes.go)
	s.db.Unscoped().Delete(&models.Job{}, "node_id = ? AND status IN ?", node.ID, []string{models.JobStatusPending, models.JobStatusRunning})
	s.db.Delete(&models.Setting{}, "key = ? AND value = ?", "master_node_id", node.ID)
	if err := forget(s.db, &node); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	result := gin.H{"removed": node.Hostname, "uninstalled": uninstalled}
	if uninstalled {
		log.Printf("🗑️ Node %s (%s) removed, agent uninstalled", node.Hostname, node.VPNIP)
	} else {
		result["uninstall_note"] = note
		log.Printf("🗑️ Node %s (%s) removed, agent not uninstalled: %s", node.Hostname, node.VPNIP, note)
	}
	c.JSON(http.StatusOK, result)
}

// GoingAway handles POST /nodes/:id/going-away: the node's agent is stopping on purpose (someone stopped the
// service, or the machine is shutting down). The outage that follows is recorded as planned. As with
// heartbeats, the node is whoever's address the request came from.
func (s *NodeService) GoingAway(c *gin.Context) {
	node, err := NodeByAddress(s.db, c)
	if err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "node not found"})
		return
	}
	now := time.Now()
	s.db.Model(node).Update("going_away_at", now)
	log.Printf("👋 %s's agent is stopping on purpose", node.Hostname)
	c.JSON(http.StatusOK, gin.H{"status": "ok"})
}
