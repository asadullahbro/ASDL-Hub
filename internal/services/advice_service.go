package services

import (
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/asdl/hub/internal/models"
)

// AdviceService answers what each machine, the Hub server included, should be told about its resources.
type AdviceService struct{ db *gorm.DB }

func NewAdviceService(db *gorm.DB) *AdviceService { return &AdviceService{db: db} }

// MachineAdvice is one machine's report.
type MachineAdvice struct {
	NodeID string   `json:"node_id,omitempty"` // empty for the Hub server
	Name   string   `json:"name"`
	Online bool     `json:"online"`
	Advice []Advice `json:"advice"`
	// Resources is what the agent last reported (swap, pressure, biggest programs); nil from older agents.
	Resources *models.NodeResources `json:"resources,omitempty"`
}

// HubAdvice is the Hub server's own reading and what to do about it.
type HubAdvice struct {
	Stats  HostStats `json:"stats"`
	Advice []Advice  `json:"advice"`
}

// Report builds the advice for the Hub server and every node.
func (s *AdviceService) Report() (HubAdvice, []MachineAdvice) {
	stats := CollectHostStats()
	var nodes []models.Node
	s.db.Order("online DESC, vpn_ip ASC").Find(&nodes)
	machines := make([]Machine, len(nodes))
	for i := range nodes {
		machines[i] = MachineFromNode(nodes[i])
	}
	hostMachine := MachineFromHost(stats)
	out := make([]MachineAdvice, 0, len(nodes))
	for i, n := range nodes {
		peers := make([]Machine, 0, len(machines))
		for j, m := range machines {
			if j != i {
				peers = append(peers, m)
			}
		}
		a := AdviceFor(machines[i], peers)
		if a == nil {
			a = []Advice{}
		}
		out = append(out, MachineAdvice{NodeID: n.ID, Name: n.Hostname, Online: n.Online, Advice: a, Resources: n.Resources})
	}
	hub := AdviceFor(hostMachine, nil)
	if hub == nil {
		hub = []Advice{}
	}
	return HubAdvice{Stats: stats, Advice: hub}, out
}

// List handles GET /advice.
func (s *AdviceService) List(c *gin.Context) {
	hub, nodes := s.Report()
	c.JSON(http.StatusOK, gin.H{"generated_at": time.Now().UTC(), "hub": hub, "nodes": nodes})
}

// Hub handles GET /system: just the Hub server.
func (s *AdviceService) Hub(c *gin.Context) {
	hub, _ := s.Report()
	c.JSON(http.StatusOK, hub)
}
