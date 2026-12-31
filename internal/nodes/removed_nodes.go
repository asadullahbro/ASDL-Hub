package nodes

import (
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"github.com/asdl/hub/internal/models"
)

// historyOf is everything that holds a node's ID and outlives the node: the column, and whether it is a list of
// IDs stored as JSON text.
var historyOf = []struct {
	model  any
	column string
	list   bool
}{
	{&models.Job{}, "node_id", false},
	{&models.NodeOutage{}, "node_id", false},
	{&models.NodeSample{}, "node_id", false},
	{&models.Deployment{}, "node_id", false},
	{&models.Move{}, "source_node_id", false},
	{&models.Move{}, "target_node_id", false},
	{&models.Migration{}, "source_node_id", false},
	{&models.Migration{}, "target_node_id", false},
	{&models.PluginSnapshot{}, "node_id", false},
	{&models.OIDCDeployment{}, "node_id", false},
	{&models.Project{}, "incompatible_nodes", true},
	{&models.HubBackupConfig{}, "nodes", true}, // so the machine gets the Hub's backups again
	{&models.HubBackup{}, "copies", true},
}

// forget deletes a node's row and remembers that it was there.
func forget(db *gorm.DB, node *models.Node) error {
	return db.Transaction(func(tx *gorm.DB) error {
		// Unscoped: a soft-deleted row would keep holding its VPN IP under the unique index, and the next
		// enrollment given that IP would fail.
		if err := tx.Unscoped().Delete(node).Error; err != nil {
			return err
		}
		return tx.Save(&models.RemovedNode{ID: node.ID, Hostname: node.Hostname, OS: node.OS, Architecture: node.Architecture,
			VPNIP: node.VPNIP, AddedAt: node.CreatedAt, RemovedAt: time.Now()}).Error
	})
}

// RemovedNodeView is a removed node with what is left of it.
type RemovedNodeView struct {
	models.RemovedNode
	Jobs    int64 `json:"jobs"`
	Outages int64 `json:"outages"`
	// NodeID is the node that looks like the same machine added again: the same name, added after the removal.
	// Only the newest removed node of a name has it.
	NodeID string `json:"node_id,omitempty"`
}

func removedNodes(db *gorm.DB) ([]RemovedNodeView, error) {
	var removed []models.RemovedNode
	if err := db.Order("removed_at DESC").Find(&removed).Error; err != nil {
		return nil, err
	}
	var nodes []models.Node
	if err := db.Find(&nodes).Error; err != nil {
		return nil, err
	}
	out := make([]RemovedNodeView, 0, len(removed))
	offered := map[string]bool{}
	for _, r := range removed {
		v := RemovedNodeView{RemovedNode: r}
		db.Model(&models.Job{}).Where("node_id = ?", r.ID).Count(&v.Jobs)
		db.Model(&models.NodeOutage{}).Where("node_id = ?", r.ID).Count(&v.Outages)
		for _, n := range nodes {
			if strings.EqualFold(n.Hostname, r.Hostname) && n.CreatedAt.After(r.RemovedAt) && !offered[n.ID] {
				v.NodeID, offered[n.ID] = n.ID, true
				break
			}
		}
		out = append(out, v)
	}
	return out, nil
}

// ListRemoved handles GET /nodes/removed.
func (s *NodeService) ListRemoved(c *gin.Context) {
	list, err := removedNodes(s.db)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, list)
}

// RestoreHistory handles POST /nodes/:id/restore-history: the node is the same machine as one removed earlier
// and takes over its history, its place in the Hub's backups and the date it was added.
func (s *NodeService) RestoreHistory(c *gin.Context) {
	var req struct {
		RemovedID string `json:"removed_id" binding:"required"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "removed_id is missing"})
		return
	}
	var node models.Node
	if err := s.db.First(&node, "id = ?", c.Param("id")).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "node not found"})
		return
	}
	var old models.RemovedNode
	if err := s.db.First(&old, "id = ?", req.RemovedID).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "there is no history of that node"})
		return
	}
	if node.CreatedAt.Before(old.RemovedAt) {
		c.JSON(http.StatusConflict, gin.H{"error": fmt.Sprintf("%s was already here when %s was removed, so it is another machine", node.Hostname, old.Hostname)})
		return
	}
	err := s.db.Transaction(func(tx *gorm.DB) error {
		// First, so that of two requests at once only one goes on
		if res := tx.Delete(&models.RemovedNode{}, "id = ?", old.ID); res.Error != nil {
			return res.Error
		} else if res.RowsAffected == 0 {
			return gorm.ErrRecordNotFound
		}
		for _, h := range historyOf {
			q := tx.Unscoped().Model(h.model)
			if h.list {
				q = q.Where(h.column+" LIKE ?", "%"+old.ID+"%").UpdateColumn(h.column, gorm.Expr("REPLACE("+h.column+", ?, ?)", old.ID, node.ID))
			} else {
				q = q.Where(h.column+" = ?", old.ID).UpdateColumn(h.column, node.ID)
			}
			if q.Error != nil {
				return fmt.Errorf("%T: %w", h.model, q.Error)
			}
		}
		return tx.Model(&models.Node{}).Where("id = ?", node.ID).UpdateColumn("created_at", old.AddedAt).Error
	})
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	log.Printf("🕘 Node %s (%s) got back the history of %s, removed %s", node.Hostname, node.VPNIP, old.Hostname, old.RemovedAt.Format(time.RFC3339))
	c.JSON(http.StatusOK, gin.H{"restored": old.Hostname})
}

// ForgetRemoved handles DELETE /nodes/removed/:id: deletes what is left of a removed node. Deploys and moves
// stay, because they are the history of apps.
func (s *NodeService) ForgetRemoved(c *gin.Context) {
	id := c.Param("id")
	err := s.db.Transaction(func(tx *gorm.DB) error {
		if res := tx.Delete(&models.RemovedNode{}, "id = ?", id); res.Error != nil {
			return res.Error
		} else if res.RowsAffected == 0 {
			return gorm.ErrRecordNotFound
		}
		for _, m := range []any{&models.Job{}, &models.NodeOutage{}, &models.NodeSample{}} {
			if err := tx.Unscoped().Where("node_id = ?", id).Delete(m).Error; err != nil {
				return err
			}
		}
		return nil
	})
	if err == gorm.ErrRecordNotFound {
		c.JSON(http.StatusNotFound, gin.H{"error": "there is no history of that node"})
		return
	} else if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"status": "deleted"})
}
