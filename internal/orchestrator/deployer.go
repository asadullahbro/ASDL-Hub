package orchestrator

import (
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/asdl/hub/internal/models"
)

// AllowEmulationEnv is the job environment variable that lets the agent run an image built for another
// architecture under QEMU.
const AllowEmulationEnv = "ASDL_ALLOW_EMULATION"

// firstAutoPort is where the hub starts assigning node ports to projects.
const firstAutoPort = 20000

const (
	TriggerCI        = "ci"
	TriggerFailover  = "failover"
	TriggerMigration = "migration"
	// TriggerRollback puts the previous image back, by hand or after a deploy that never came up.
	TriggerRollback = "rollback"
	// TriggerManual covers deploys started from the dashboard or API:
	// creating a project, changing its config, or pressing Redeploy.
	TriggerManual = "manual"
)

// DeployMeta describes where a deploy came from, for the deployment record.
type DeployMeta struct {
	Trigger    string
	Repository string
	Branch     string
	Commit     string
}

// Deployer starts a project's container on a node. CI deploys, failovers and
// migrations all go through it, so every start gets the project's secrets,
// ports and a registry login, and JobService.Complete records the outcome.
type Deployer struct {
	db *gorm.DB
}

func NewDeployer(db *gorm.DB) *Deployer {
	return &Deployer{db: db}
}

// Dispatch queues a deploy job for project on node and records it as the
// project's current deployment.
func (d *Deployer) Dispatch(project *models.Project, node *models.Node, image string, meta DeployMeta) (*models.Job, *models.Deployment, error) {
	var job *models.Job
	var dep *models.Deployment
	err := d.db.Transaction(func(tx *gorm.DB) error {
		var err error
		job, dep, err = (&Deployer{db: tx}).dispatch(project, node, image, meta)
		return err
	})
	if err != nil {
		return nil, nil, err
	}
	project.DeploymentID = dep.ID
	return job, dep, nil
}

func (d *Deployer) dispatch(project *models.Project, node *models.Node, image string, meta DeployMeta) (*models.Job, *models.Deployment, error) {
	if err := d.guardUnresolvedMove(project, node, meta); err != nil {
		return nil, nil, err
	}
	spec := DeploySpec{
		Project:           project,
		Image:             image,
		PreferredHostPort: d.preferredHostPort(project, node.ID),
		Plugins:           resolvePlugins(d.db, project),
	}
	move, err := d.prepareSnapshots(project, node, meta, spec.Plugins)
	if err != nil {
		return nil, nil, err
	}

	var env []string
	if strings.HasPrefix(image, "ghcr.io/") {
		var token models.GitHubToken
		if d.db.Order("created_at desc").First(&token).Error == nil && token.Token != "" {
			env = append(env, RegistryTokenEnv+"="+string(token.Token))
			spec.RegistryLogin = true
		}
	}
	command, projectEnv := BuildDeployCommand(spec)
	env = append(env, projectEnv...)
	if project.Emulate {
		env = append(env, AllowEmulationEnv+"=true") // the agent may run an other-arch image under QEMU
	}

	now := time.Now()
	job := &models.Job{
		ID:          uuid.New().String(),
		NodeID:      node.ID,
		Type:        models.JobTypeDeploy,
		Status:      models.JobStatusPending,
		Command:     command,
		Environment: env,
		MaxRetries:  1,
		Scope:       models.AppScope(project.ID),
		CreatedAt:   now,
	}
	if project.Emulate {
		job.Payload = &models.JobPayload{Image: image, ContainerName: project.Name, Operation: "deploy", AllowEmulation: true}
	}
	dep := &models.Deployment{
		ID:            uuid.New().String(),
		ProjectID:     project.ID,
		Trigger:       meta.Trigger,
		JobID:         job.ID,
		NodeID:        node.ID,
		Repository:    meta.Repository,
		Branch:        meta.Branch,
		Commit:        meta.Commit,
		ImageName:     image,
		ContainerName: project.Name,
		Ports:         project.Ports,
		Volumes:       project.Volumes,
		Type:          models.DeploymentTypeDocker,
		Status:        models.DeploymentStatusPending,
		CreatedAt:     now,
	}
	if err := d.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(job).Error; err != nil {
			return fmt.Errorf("failed to create deploy job: %w", err)
		}
		if err := tx.Create(dep).Error; err != nil {
			return fmt.Errorf("failed to create deployment record: %w", err)
		}
		if move != nil {
			move.DeploymentID, move.DeployJobID = dep.ID, job.ID
			if err := tx.Create(move).Error; err != nil {
				return fmt.Errorf("failed to record move: %w", err)
			}
		}
		return tx.Model(&models.Project{}).Where("id = ?", project.ID).Update("deployment_id", dep.ID).Error
	}); err != nil {
		return nil, nil, err
	}
	log.Printf("🚀 Deploy queued: %s (%s) on %s [%s, job %s]", project.Name, image, node.Hostname, meta.Trigger, job.ID)
	return job, dep, nil
}

// guardUnresolvedMove stops a deploy from starting a second copy of a project whose last move has not settled
// (see moves.go). Automatic deploys (CI, failover, restarts, further moves) wait for the move to settle. A person
// pressing Redeploy takes over: the move is dropped and the destination fenced. A failover is also allowed once
// the source node is offline, because then the move cannot be finished or undone, and a failover is exactly what
// an offline node gets.
func (d *Deployer) guardUnresolvedMove(project *models.Project, node *models.Node, meta DeployMeta) error {
	mv := unresolvedMove(d.db, project.ID)
	if mv == nil {
		return nil
	}
	coord := &moveCoordinator{db: d.db}
	switch meta.Trigger {
	case TriggerManual:
		coord.supersede(mv, project)
		return nil
	case TriggerFailover:
		var source models.Node
		if d.db.First(&source, "id = ?", mv.SourceNodeID).Error != nil || !source.Online {
			coord.supersede(mv, project)
			return nil
		}
	}
	return fmt.Errorf("a move of %s is still being settled (%s); it can be redeployed by hand once it is, or right now from the dashboard", project.Name, mv.Phase)
}

// preferredHostPort keeps a project on the node port it already has on that
// node, and otherwise picks the lowest port no other project on the node uses.
// The node still checks the port is free and moves up if it isn't.
func (d *Deployer) preferredHostPort(project *models.Project, nodeID string) int {
	node := models.Node{ID: nodeID}
	d.db.First(&node, "id = ?", nodeID) // without it only the Hub's own records count
	used := usedHostPorts(d.db, &node, project)

	if project.NodeID == nodeID && len(project.Ports) > 0 {
		if host, _, err := models.ParsePortMapping(project.Ports[0]); err == nil {
			if n, _ := strconv.Atoi(host); !used[n] {
				return n
			}
		}
	}
	for port := firstAutoPort; ; port++ {
		if !used[port] {
			return port
		}
	}
}

// prepareSnapshots gives plugins that keep their data on the Hub what a deploy needs to restore it. On a planned
// move (the old node is still up) it also asks the old node for a last snapshot and makes the new node wait for
// it, so a move loses nothing; after a crash the newest stored snapshot is used.
func (d *Deployer) prepareSnapshots(project *models.Project, node *models.Node, meta DeployMeta, plugins []ResolvedPlugin) (*models.Move, error) {
	var source models.Node
	moving := meta.Trigger == TriggerMigration && project.NodeID != "" && project.NodeID != node.ID &&
		d.db.First(&source, "id = ?", project.NodeID).Error == nil && source.Online
	var snapshotJobs []string
	for i := range plugins {
		after := ""
		if moving && plugins[i].Snapshot != nil && snapshotsEnabled() {
			fillSnapshot(project, &plugins[i], "")
			job, err := newSnapshotJob(d.db, project, source.ID, plugins[i], models.SnapshotMove)
			if err != nil {
				return nil, fmt.Errorf("could not queue final snapshot of %s/%s: %w", project.Name, plugins[i].PluginID, err)
			}
			after = job.ID
			snapshotJobs = append(snapshotJobs, job.ID)
		}
		fillSnapshot(project, &plugins[i], after)
	}
	if len(snapshotJobs) == 0 {
		return nil, nil
	}
	// The destination may only start from these snapshots, and the source stays frozen until the Hub knows how
	// the move ended (moves.go). The record is completed once the deploy job exists.
	return &models.Move{ID: uuid.New().String(), ProjectID: project.ID, SourceNodeID: source.ID, TargetNodeID: node.ID,
		SnapshotJobs: strings.Join(snapshotJobs, ","), Phase: models.MovePhaseActive, CreatedAt: time.Now(), UpdatedAt: time.Now()}, nil
}
