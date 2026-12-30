package orchestrator

import (
	"fmt"
	"math"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/asdl/hub/internal/models"
	"github.com/asdl/hub/internal/nodes"
)

// A node needs this much memory and disk free (share of its total) to take another app comfortably. Nodes
// short of either are only used when no node has enough.
const (
	minFreeMemoryShare = 0.10
	minFreeDiskShare   = 0.05
	// A node that went quiet in the last day scores this much lower for each outage: it is flapping.
	recentOutagePenalty = 15.0
)

// publishedPortRe finds the host port in Docker's port text, e.g. "0.0.0.0:20005->3000/tcp".
var publishedPortRe = regexp.MustCompile(`:(\d+)->`)

// ownsContainer reports whether c is one of project's containers (the app or a plugin beside it), which a deploy
// of the project replaces rather than clashes with.
func ownsContainer(c models.NodeContainer, project *models.Project) bool {
	if c.ProjectID != "" {
		return c.ProjectID == project.ID
	}
	return c.Name == project.Name || strings.HasPrefix(c.Name, project.Name+"-")
}

// usedHostPorts is every host port on node that something other than project holds: ports the Hub has given
// other apps there, and ports the node's agent reports published, which also covers containers the Hub did not
// start.
func usedHostPorts(db *gorm.DB, node *models.Node, project *models.Project) map[int]bool {
	used := make(map[int]bool)
	var others []models.Project
	db.Where("node_id = ? AND id != ?", node.ID, project.ID).Find(&others)
	for _, o := range others {
		for _, m := range o.Ports {
			if host, _, err := models.ParsePortMapping(m); err == nil {
				n, _ := strconv.Atoi(host)
				used[n] = true
			}
		}
	}
	for _, c := range node.Containers {
		if ownsContainer(c, project) {
			continue
		}
		for _, m := range publishedPortRe.FindAllStringSubmatch(c.Ports, -1) {
			n, _ := strconv.Atoi(m[1])
			used[n] = true
		}
	}
	return used
}

// fixedPortClash returns the first of project's fixed host ports that is already taken on node, or 0. Apps on
// automatic ports never clash: the Hub and the agent pick them a free one.
func fixedPortClash(db *gorm.DB, node *models.Node, project *models.Project) int {
	if project.AutoPort || len(project.Ports) == 0 {
		return 0
	}
	used := usedHostPorts(db, node, project)
	for _, m := range project.Ports {
		if host, _, err := models.ParsePortMapping(m); err == nil {
			if n, _ := strconv.Atoi(host); used[n] {
				return n
			}
		}
	}
	return 0
}

// archAllowed reports whether project may be placed on node as far as architecture goes: its image is built for
// the node's architecture, or its platforms are unknown (then it is tried), or emulation is on. A node where an
// image of unknown platforms already failed with an architecture mismatch is not tried again unless emulating.
func archAllowed(project *models.Project, node *models.Node) bool {
	if project.Emulate {
		return true
	}
	for _, id := range project.IncompatibleNodes {
		if id == node.ID {
			return false
		}
	}
	return project.NativeOn(node.Architecture)
}

// NoCompatibleNodeMessage is why nothing can run project: its image is built for architectures no online node has.
func NoCompatibleNodeMessage(project *models.Project) string {
	var archs []string
	for _, pl := range models.CleanPlatforms(project.Platforms) {
		archs = append(archs, strings.TrimPrefix(pl, "linux/"))
	}
	if len(archs) == 0 {
		return "no node can run this image"
	}
	return fmt.Sprintf("image is %s only; no %s node online", strings.Join(models.CleanPlatforms(project.Platforms), ", "), strings.Join(archs, "/"))
}

// placementCandidate is what the ranking knows about a node that could take an app.
type placementCandidate struct {
	Node         models.Node
	Uptime7d     float64 // 0-100; negative when the node has no uptime record yet
	OutagesToday int     // unplanned outages in the last 24 hours
	IsMaster     bool
	// Balanced ranks by Load (apps per GB of RAM once this app is added) instead of the master and the score.
	Balanced bool
	Load     float64
	// Emulated is true when the app's image is built for another architecture than this node's and the app is
	// allowed to run emulated there. Native nodes rank ahead of it.
	Emulated bool
}

// score is the node's health score blended with how reliably it has actually stayed up, minus a penalty for
// each outage in the last day. Downtime counts heavily (each 1% down costs 3 points of the reliability score),
// because a node that looks healthy right now but was gone for a day last week is the one that fails you again.
// A node with no uptime record is judged on its health score alone.
func (c placementCandidate) score() float64 {
	s := float64(c.Node.HealthScore)
	if c.Uptime7d >= 0 {
		reliability := math.Max(0, 100-(100-c.Uptime7d)*3)
		s = s*0.4 + reliability*0.6
	}
	return s - recentOutagePenalty*float64(c.OutagesToday)
}

// hasHeadroom is true when the node has room to spare, or when it has not reported its totals (so it cannot be judged).
func (c placementCandidate) hasHeadroom() bool {
	n := c.Node
	if n.MemoryTotal > 0 && float64(n.MemoryTotal-n.MemoryUsed)/float64(n.MemoryTotal) < minFreeMemoryShare {
		return false
	}
	if n.DiskTotal > 0 && float64(n.DiskTotal-n.DiskUsed)/float64(n.DiskTotal) < minFreeDiskShare {
		return false
	}
	return true
}

// rankPlacements orders candidates best first: nodes with headroom ahead of nodes without, the master node
// ahead of the others within each group (it is where the Hub keeps its own things), then by score, then by name
// so the order never depends on how the database happened to return them.
func rankPlacements(cands []placementCandidate) []placementCandidate {
	out := append([]placementCandidate(nil), cands...)
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.hasHeadroom() != b.hasHeadroom() {
			return a.hasHeadroom()
		}
		if a.Emulated != b.Emulated {
			return !a.Emulated
		}
		if a.Balanced && b.Balanced && a.Load != b.Load {
			return a.Load < b.Load
		}
		if a.IsMaster != b.IsMaster {
			return a.IsMaster
		}
		if sa, sb := a.score(), b.score(); sa != sb {
			return sa > sb
		}
		return a.Node.Hostname < b.Node.Hostname
	})
	return out
}

// placementCandidates gathers the nodes that could take the project (online, not in maintenance, not the one it
// is on, not one a failover to just failed on, not one where its fixed port is taken, and not one whose
// architecture its image does not support), with the facts the
// ranking needs.
func placementCandidates(db *gorm.DB, project *models.Project, excluded []string, now time.Time) []placementCandidate {
	q := db.Scopes(models.Available).Where("id != ?", project.NodeID)
	if len(excluded) > 0 {
		q = q.Where("id NOT IN ?", excluded)
	}
	var online []models.Node
	q.Find(&online)

	var master models.Setting
	hasMaster := db.First(&master, "key = ?", "master_node_id").Error == nil
	balanced := IsBalanced(db)
	var counts map[string]int
	if balanced {
		hasMaster = false // balancing replaces the master's pull
		counts = appCounts(db)
	}
	since := nodes.OutageTrackingSince(db, now)
	dayAgo := now.Add(-24 * time.Hour)

	cands := make([]placementCandidate, 0, len(online))
	for i := range online {
		if port := fixedPortClash(db, &online[i], project); port != 0 {
			continue // its docker run would fail: "port is already allocated"
		}
		if !archAllowed(project, &online[i]) {
			continue // the image would crash there with "exec format error"
		}
		c := placementCandidate{Node: online[i], Uptime7d: -1, Emulated: !project.NativeOn(online[i].Architecture), IsMaster: hasMaster && online[i].ID == master.Value}
		if balanced {
			c.Balanced, c.Load = true, appLoad(counts[online[i].ID]+1, &online[i])
		}
		if u := nodes.UptimeOf(db, &online[i], now, since); u.Uptime7d != nil {
			c.Uptime7d = *u.Uptime7d
		}
		var today int64
		// Planned stops (someone stopped the agent, a clean shutdown) don't make a node unreliable.
		db.Model(&models.NodeOutage{}).Where("node_id = ? AND NOT planned AND (ended_at IS NULL OR ended_at > ?)", online[i].ID, dayAgo).Count(&today)
		c.OutagesToday = int(today)
		cands = append(cands, c)
	}
	return cands
}

// PlacementOption is one node as GET /projects/:id/placement describes it.
type PlacementOption struct {
	NodeID       string   `json:"node_id"`
	Hostname     string   `json:"hostname"`
	Score        float64  `json:"score"`
	HealthScore  int      `json:"health_score"`
	Uptime7d     *float64 `json:"uptime_7d"`
	OutagesToday int      `json:"outages_24h"`
	FreeMemory   *int     `json:"free_memory_percent"`
	FreeDisk     *int     `json:"free_disk_percent"`
	Headroom     bool     `json:"headroom"`
	Master       bool     `json:"master"`
	Recommended  bool     `json:"recommended"`
	Architecture string   `json:"architecture"`
	// Emulated is true when the app would run under emulation there.
	Emulated bool `json:"emulated"`
}

func freePercent(total, used int64) *int {
	if total <= 0 {
		return nil
	}
	p := int(float64(total-used) / float64(total) * 100)
	return &p
}

// GetPlacement handles GET /projects/:id/placement: the nodes the project could move to, best first.
func (s *HealthService) GetPlacement(c *gin.Context) {
	var project models.Project
	if err := s.db.First(&project, "id = ?", c.Param("id")).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "project not found"})
		return
	}
	ranked := rankPlacements(placementCandidates(s.db, &project, nil, time.Now()))
	options := make([]PlacementOption, 0, len(ranked))
	for i, r := range ranked {
		o := PlacementOption{
			NodeID: r.Node.ID, Hostname: r.Node.Hostname, Score: r.score(), HealthScore: r.Node.HealthScore,
			OutagesToday: r.OutagesToday, FreeMemory: freePercent(r.Node.MemoryTotal, r.Node.MemoryUsed),
			FreeDisk: freePercent(r.Node.DiskTotal, r.Node.DiskUsed), Headroom: r.hasHeadroom(),
			Master: r.IsMaster, Recommended: i == 0, Architecture: r.Node.Architecture, Emulated: r.Emulated,
		}
		if r.Uptime7d >= 0 {
			u := r.Uptime7d
			o.Uptime7d = &u
		}
		options = append(options, o)
	}
	c.JSON(http.StatusOK, gin.H{"project_id": project.ID, "node_id": project.NodeID, "options": options})
}
