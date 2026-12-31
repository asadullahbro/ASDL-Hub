package nodes

import (
	"log"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/asdl/hub/internal/models"
)

const uninstallTooOld = "This agent is too old to uninstall itself"

// AgentUninstallCommand is the command of an agent_uninstall job. Agents that know the job type ignore it and
// uninstall themselves right after reporting the job completed; older ones run it, and so fail cleanly.
const AgentUninstallCommand = `echo "` + uninstallTooOld + `"
exit 1
`

const uninstallByHand = " To remove it from the machine: sudo asdl-agent uninstall"

// How long a removal waits for the agent, how often it looks, and how long it leaves the tunnel up after the
// agent's report, so the agent gets the Hub's answer to it before it is cut off.
const (
	uninstallWait   = 45 * time.Second
	uninstallPoll   = 500 * time.Millisecond
	uninstallSettle = 2 * time.Second
)

// uninstallAgent asks the node's agent to uninstall itself and waits for its answer. When it didn't work, note
// says why and what to do instead.
func (s *NodeService) uninstallAgent(node *models.Node) (done bool, note string) {
	// The agent takes this key out of the user's authorized_keys.
	var key models.NodeSSHKey
	s.db.Where("node_id = ?", node.ID).Limit(1).Find(&key)
	job := models.Job{
		ID:      uuid.New().String(),
		NodeID:  node.ID,
		Type:    models.JobTypeAgentUninstall,
		Status:  models.JobStatusPending,
		Command: AgentUninstallCommand,
		Environment: []string{
			"ASDL_SSH_PUBLIC_KEY=" + strings.TrimSpace(key.PublicKey),
			"ASDL_SSH_USER=" + key.SSHUser,
		},
		CreatedAt: time.Now(),
	}
	if err := s.db.Create(&job).Error; err != nil {
		log.Printf("⚠️ Could not ask %s's agent to uninstall itself: %v", node.Hostname, err)
		return false, "The Hub could not ask the agent to uninstall itself." + uninstallByHand
	}

	unfinished := []string{models.JobStatusPending, models.JobStatusRunning}
	for deadline := time.Now().Add(s.uninstallWait); ; time.Sleep(s.uninstallPoll) {
		late := time.Now().After(deadline)
		if late {
			// Only if still unfinished: an answer that arrives right now counts.
			s.db.Model(&models.Job{}).Where("id = ? AND status IN ?", job.ID, unfinished).
				Updates(map[string]interface{}{"status": models.JobStatusCancelled, "completed_at": time.Now()})
		}
		var now models.Job
		s.db.Select("status", "logs").Limit(1).Find(&now, "id = ?", job.ID)
		switch {
		case now.Status == models.JobStatusCompleted:
			time.Sleep(s.uninstallSettle)
			return true, ""
		case now.Status == models.JobStatusFailed && strings.Contains(now.Logs, uninstallTooOld):
			return false, uninstallTooOld + "." + uninstallByHand
		case now.Status == models.JobStatusFailed:
			return false, "The agent could not uninstall itself." + uninstallByHand
		case late:
			return false, "The agent didn't answer." + uninstallByHand
		}
	}
}

// cancelLeftoverUninstalls drops uninstalls a removal was waiting on when the Hub stopped: that removal never
// finished, so the agent must not act on it later.
func (s *NodeService) cancelLeftoverUninstalls() {
	s.db.Model(&models.Job{}).Where("type = ? AND status = ?", models.JobTypeAgentUninstall, models.JobStatusPending).
		Updates(map[string]interface{}{"status": models.JobStatusCancelled, "completed_at": time.Now()})
}

// setRemovalMaintenance keeps new apps off a node while its agent uninstalls itself. Unlike maintenance an
// operator starts, it moves nothing and announces nothing.
func (s *NodeService) setRemovalMaintenance(node *models.Node, on bool) error {
	updates := map[string]interface{}{"maintenance": on, "maintenance_since": nil, "maintenance_by": ""}
	if on {
		updates["maintenance_since"], updates["maintenance_by"] = time.Now(), "node removal"
	}
	return s.db.Model(&models.Node{}).Where("id = ?", node.ID).Updates(updates).Error
}

// appsOn lists the apps that run on a node.
func (s *NodeService) appsOn(nodeID string) (apps []string) {
	s.db.Model(&models.Project{}).Where("node_id = ?", nodeID).Order("name").Pluck("name", &apps)
	return apps
}

// appsArrivingOn lists the apps being deployed to a node. They only count as running there once that is done.
func (s *NodeService) appsArrivingOn(nodeID string) (apps []string) {
	jobs := s.db.Model(&models.Job{}).Select("id").Where("node_id = ? AND type = ? AND status IN ?",
		nodeID, models.JobTypeDeploy, []string{models.JobStatusPending, models.JobStatusRunning})
	deploys := s.db.Model(&models.Deployment{}).Select("project_id").Where("job_id IN (?)", jobs)
	s.db.Model(&models.Project{}).Where("id IN (?)", deploys).Order("name").Pluck("name", &apps)
	return apps
}
