package models

import "time"

// Move is the Hub's record of one planned move of a project whose plugins keep
// snapshots. It exists so that, whatever fails, at most one node ever runs the
// project: the Hub only restarts the source once it has proof that the
// destination holds nothing (see services/moves.go).
type Move struct {
	ID           string `gorm:"primaryKey;size:36" json:"id"`
	ProjectID    string `gorm:"size:36;not null;index" json:"project_id"`
	SourceNodeID string `gorm:"size:36;not null" json:"source_node_id"`
	TargetNodeID string `gorm:"size:36;not null" json:"target_node_id"`
	// DeploymentID and DeployJobID are the deploy on the destination.
	DeploymentID string `gorm:"size:36;index" json:"deployment_id"`
	DeployJobID  string `gorm:"size:36" json:"deploy_job_id"`
	// SnapshotJobs are the final-snapshot jobs on the source, one per plugin, comma separated.
	SnapshotJobs string `gorm:"type:text" json:"snapshot_jobs"`
	Phase        string `gorm:"size:20;not null;index" json:"phase"`
	// DestClean is true when the destination's deploy was cancelled before any node claimed it: nothing ever ran there.
	DestClean      bool      `json:"dest_clean"`
	FenceJobID     string    `gorm:"size:36" json:"fence_job_id"`
	FenceAttempts  int       `json:"fence_attempts"`
	ResumeJobID    string    `gorm:"size:36" json:"resume_job_id"`
	ResumeAttempts int       `json:"resume_attempts"`
	Note           string    `gorm:"type:text" json:"note"`
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`
}

const (
	// MovePhaseActive: the source is being frozen and snapshotted, the destination waits for it, then starts.
	MovePhaseActive = "active"
	// MovePhaseRollingBack: the move failed or timed out. The source stays stopped until the destination is
	// proven to hold nothing (a fence job on it finished).
	MovePhaseRollingBack = "rolling_back"
	// MovePhaseResuming: the destination is fenced; the source is being started again.
	MovePhaseResuming = "resuming"
	// MovePhaseCommitted: the destination runs the project and is now its only copy.
	MovePhaseCommitted = "committed"
	// MovePhaseRecovered: the move was abandoned and the source runs the project again.
	MovePhaseRecovered = "recovered"
	// MovePhaseSuperseded: a person redeployed the project by hand before the move settled.
	MovePhaseSuperseded = "superseded"
)

// Unresolved reports whether the move still decides where the project may run.
func (m *Move) Unresolved() bool {
	return m.Phase == MovePhaseActive || m.Phase == MovePhaseRollingBack || m.Phase == MovePhaseResuming
}
