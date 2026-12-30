package orchestrator

import (
	"log"
	"net/http"
	"sort"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/asdl/hub/internal/models"
)

// Placement modes. "default" keeps apps on the master node when one is set and otherwise picks the healthiest
// node; "balanced" spreads apps over the online nodes in proportion to their memory.
const (
	settingPlacementMode = "placement_mode"
	PlacementDefault     = "default"
	PlacementBalanced    = "balanced"
)

// PlacementMode is the saved mode, "default" when none was chosen.
func PlacementMode(db *gorm.DB) string {
	var s models.Setting
	if db.First(&s, "key = ?", settingPlacementMode).Error == nil && s.Value == PlacementBalanced {
		return PlacementBalanced
	}
	return PlacementDefault
}

// IsBalanced reports whether apps are spread over the nodes.
func IsBalanced(db *gorm.DB) bool { return PlacementMode(db) == PlacementBalanced }

// memoryGB is the node's RAM in GB, 1 when it has not reported it so an unknown node is not treated as unlimited.
func memoryGB(n *models.Node) float64 {
	if n.MemoryTotal <= 0 {
		return 1
	}
	return float64(n.MemoryTotal) / (1 << 30)
}

// appLoad is how many apps each GB of the node's RAM carries when it runs apps apps.
func appLoad(apps int, n *models.Node) float64 { return float64(apps) / memoryGB(n) }

// appCounts is the number of apps on each node.
func appCounts(db *gorm.DB) map[string]int {
	var rows []struct {
		NodeID string
		N      int
	}
	db.Model(&models.Project{}).Select("node_id, count(*) AS n").Group("node_id").Scan(&rows)
	out := make(map[string]int, len(rows))
	for _, r := range rows {
		out[r.NodeID] = r.N
	}
	return out
}

// BalancedNode is the available node that would carry the least per GB of RAM with one more app, among nodes
// with headroom when there are any. Ties go to the healthier node. Nil when no node is available.
// project, when given, limits it to nodes its image can run on.
func BalancedNode(db *gorm.DB, project *models.Project) *models.Node {
	var nodes []models.Node
	db.Scopes(models.Available).Find(&nodes)
	counts := appCounts(db)
	cands := make([]placementCandidate, 0, len(nodes))
	for _, n := range nodes {
		if project != nil && !project.CanRunOn(&n) {
			continue
		}
		cands = append(cands, placementCandidate{Node: n, Uptime7d: -1, Balanced: true, Load: appLoad(counts[n.ID]+1, &n)})
	}
	ranked := rankPlacements(cands)
	if len(ranked) == 0 {
		return nil
	}
	return &ranked[0].Node
}

// RebalanceMove is one app the rebalance would move.
type RebalanceMove struct {
	ProjectID string `json:"project_id"`
	Project   string `json:"project"`
	FromID    string `json:"from_node_id"`
	From      string `json:"from"`
	ToID      string `json:"to_node_id"`
	To        string `json:"to"`
}

// NodeBalance is one node's share of the apps.
type NodeBalance struct {
	NodeID   string  `json:"node_id"`
	Hostname string  `json:"hostname"`
	Apps     int     `json:"apps"`
	MemoryGB float64 `json:"memory_gb"`
	Load     float64 `json:"apps_per_gb"`
}

// planRebalance moves apps one at a time from the node carrying the most per GB of RAM to the one carrying the
// least, as long as a move lowers the heavier side's load without making the lighter one heavier than that.
// Pinned apps, apps already moving, and apps whose fixed port is taken on the target stay where they are.
func planRebalance(db *gorm.DB) ([]RebalanceMove, []NodeBalance) {
	var nodes []models.Node
	db.Scopes(models.Available).Order("hostname").Find(&nodes)
	counts := appCounts(db)

	var moving []string
	db.Model(&models.Migration{}).Where("status IN ?", []string{models.MigrationStatusPending, models.MigrationStatusRunning}).Pluck("project_id", &moving)
	busy := make(map[string]bool, len(moving))
	for _, id := range moving {
		busy[id] = true
	}

	var projects []models.Project
	db.Where("pinned = ? AND image <> ''", false).Order("name").Find(&projects)
	byNode := make(map[string][]models.Project)
	for _, p := range projects {
		if !busy[p.ID] {
			byNode[p.NodeID] = append(byNode[p.NodeID], p)
		}
	}

	var moves []RebalanceMove
	for len(moves) < 50 && len(nodes) > 1 {
		sort.SliceStable(nodes, func(i, j int) bool {
			return appLoad(counts[nodes[i].ID], &nodes[i]) > appLoad(counts[nodes[j].ID], &nodes[j])
		})
		moved := false
		for si := 0; si < len(nodes) && !moved; si++ {
			src := &nodes[si]
			for ti := len(nodes) - 1; ti > si && !moved; ti-- {
				dst := &nodes[ti]
				before := appLoad(counts[src.ID], src)
				if after := appLoad(counts[dst.ID]+1, dst); after >= before || appLoad(counts[src.ID]-1, src) >= before {
					continue
				}
				if !(candidateOf(dst).hasHeadroom()) {
					continue
				}
				for k, p := range byNode[src.ID] {
					if fixedPortClash(db, dst, &p) != 0 || !p.NativeOn(dst.Architecture) {
						continue
					}
					moves = append(moves, RebalanceMove{ProjectID: p.ID, Project: p.Name, FromID: src.ID, From: src.Hostname, ToID: dst.ID, To: dst.Hostname})
					byNode[src.ID] = append(byNode[src.ID][:k:k], byNode[src.ID][k+1:]...)
					counts[src.ID]--
					counts[dst.ID]++
					moved = true
					break
				}
			}
		}
		if !moved {
			break
		}
	}

	bal := make([]NodeBalance, 0, len(nodes))
	for i := range nodes {
		n := &nodes[i]
		bal = append(bal, NodeBalance{NodeID: n.ID, Hostname: n.Hostname, Apps: counts[n.ID], MemoryGB: memoryGB(n), Load: appLoad(counts[n.ID], n)})
	}
	sort.SliceStable(bal, func(i, j int) bool { return bal[i].Hostname < bal[j].Hostname })
	return moves, bal
}

func candidateOf(n *models.Node) placementCandidate { return placementCandidate{Node: *n} }

// PlacementHandlers serves the placement mode and the rebalance.
type PlacementHandlers struct {
	db        *gorm.DB
	migration *MigrationService
}

func NewPlacementHandlers(db *gorm.DB, m *MigrationService) *PlacementHandlers {
	return &PlacementHandlers{db: db, migration: m}
}

// Get handles GET /settings/placement: the mode and how the apps sit on the online nodes now.
func (h *PlacementHandlers) Get(c *gin.Context) {
	_, bal := planRebalance(h.db)
	c.JSON(http.StatusOK, gin.H{"mode": PlacementMode(h.db), "nodes": bal})
}

// Put handles PUT /settings/placement {"mode": "default" | "balanced"}.
func (h *PlacementHandlers) Put(c *gin.Context) {
	var req struct {
		Mode string `json:"mode"`
	}
	if err := c.ShouldBindJSON(&req); err != nil || (req.Mode != PlacementDefault && req.Mode != PlacementBalanced) {
		c.JSON(http.StatusBadRequest, gin.H{"error": `mode must be "default" or "balanced"`})
		return
	}
	if err := h.db.Save(&models.Setting{Key: settingPlacementMode, Value: req.Mode, UpdatedAt: time.Now()}).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"mode": req.Mode})
}

// Preview handles GET /settings/placement/rebalance: the moves a rebalance would make. Nothing moves.
func (h *PlacementHandlers) Preview(c *gin.Context) {
	moves, bal := planRebalance(h.db)
	c.JSON(http.StatusOK, gin.H{"moves": moves, "nodes": bal})
}

// Run handles POST /settings/placement/rebalance: starts the moves the preview shows.
func (h *PlacementHandlers) Run(c *gin.Context) {
	moves, _ := planRebalance(h.db)
	for _, m := range moves {
		log.Printf("Rebalance: moving %s %s → %s", m.Project, m.From, m.To)
		go h.migration.MigrateToNode(m.ProjectID, m.ToID)
	}
	c.JSON(http.StatusOK, gin.H{"moves": moves})
}
