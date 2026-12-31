package orchestrator

import (
	"time"

	"gorm.io/gorm"

	"github.com/asdl/hub/internal/hubbackup"
	"github.com/asdl/hub/internal/models"
)

// restoredAt is when this Hub was restored from a backup, or zero.
func restoredAt(db *gorm.DB) time.Time {
	var s models.Setting
	if db.Limit(1).Find(&s, "key = ?", hubbackup.RestoredAtKey).RowsAffected == 0 {
		return time.Time{}
	}
	t, _ := time.Parse(time.RFC3339, s.Value)
	return t
}

// WaitingForNode reports whether the node hasn't sent a heartbeat since the Hub was restored on a new server. Its apps
// kept running all along, but it may need a while to find the Hub again. Counting it as down would start second copies
// of apps that still run.
func WaitingForNode(db *gorm.DB, nodeID string) bool {
	at := restoredAt(db)
	if at.IsZero() {
		return false
	}
	var node models.Node
	return db.Limit(1).Find(&node, "id = ?", nodeID).RowsAffected > 0 && node.LastHeartbeat.Before(at)
}
