package models

import (
	"time"

	"gorm.io/gorm"
)

type JobPayload struct {
	Image         string    `json:"image"`
	ContainerName string    `json:"container_name"`
	SourceNodeIP  string    `json:"source_node_ip"`
	Repository    string    `json:"repository"`
	Branch        string    `json:"branch"`
	BuildCommand  string    `json:"build_command"`
	StartCommand  string    `json:"start_command"`
	InstallCmd    string    `json:"install_cmd"`
	LastDeployed  time.Time `json:"last_deployed"`
	Ports         []string  `json:"ports"`
	Volumes       []string  `json:"volumes"`
	EnvVars       []EnvVar  `json:"env_vars"`
	Operation     string    `json:"operation"` // "stop", "start", "deploy", "migrate"
	MigrationID   string    `json:"migration_id"`
	// AllowEmulation lets the agent run an image built for another architecture under QEMU.
	AllowEmulation bool `json:"allow_emulation"`
}

type Job struct {
	ID          string           `gorm:"primaryKey;size:36" json:"id"`
	NodeID      string           `gorm:"index;not null" json:"node_id"`
	Type        string           `gorm:"size:50;not null" json:"type"`
	Status      string           `gorm:"size:20;not null;default:pending" json:"status"`
	Command     string           `gorm:"type:text" json:"command"`
	Payload     *JobPayload      `gorm:"serializer:json" json:"payload,omitempty"`
	WorkingDir  string           `gorm:"size:255" json:"working_dir"`
	Environment EncryptedStrings `gorm:"type:text" json:"environment"`
	Logs        string           `gorm:"type:text" json:"logs"`
	ExitCode    int              `json:"exit_code"`
	// ErrorCode is the agent's reason code for a failure ("arch_mismatch").
	ErrorCode  string `gorm:"size:50" json:"error_code,omitempty"`
	Retries    int    `json:"retries"`
	MaxRetries int    `json:"max_retries"`
	Timeout    int    `json:"timeout"`
	// Scope is what the job works on, "app:<project id>" or "container:<name>". Jobs with different scopes may
	// run at the same time on a node that allows parallel jobs; jobs with the same scope run one after another,
	// and a job with no scope (agent updates, ad-hoc commands) runs alone.
	Scope       string         `gorm:"size:200;index" json:"scope,omitempty"`
	CreatedAt   time.Time      `json:"created_at"`
	StartedAt   *time.Time     `json:"started_at,omitempty"`
	CompletedAt *time.Time     `json:"completed_at,omitempty"`
	DeletedAt   gorm.DeletedAt `gorm:"index" json:"-"`
}

const (
	JobStatusPending   = "pending"
	JobStatusRunning   = "running"
	JobStatusCompleted = "completed"
	JobStatusFailed    = "failed"
	JobStatusCancelled = "cancelled"
)

// ErrorCodeArchMismatch is what the agent reports when the image cannot run on its node's architecture.
const ErrorCodeArchMismatch = "arch_mismatch"

const (
	JobTypeDeploy  = "deploy"
	JobTypeRestart = "restart"
	JobTypeCommand = "command"
	// JobTypeLogsFollow streams a container's logs until its timeout; the agent runs it beside its queue.
	JobTypeLogsFollow    = "logs_follow"
	JobTypeBackup        = "backup"
	JobTypeUpdate        = "update"
	JobTypeMigrateStart  = "migrate_start"
	JobTypeMigrateStop   = "migrate_stop"
	JobTypeFailoverStart = "failover_start"
	JobTypeFailoverStop  = "failover_stop"
	JobTypeImagePull     = "image_pull"
	JobTypeImagePush     = "image_push"
	// JobTypeAgentUninstall asks the agent to uninstall itself, when its node is removed.
	JobTypeAgentUninstall = "agent_uninstall"
)

// AppScope is the Scope of a job that works on one app (project).
func AppScope(projectID string) string { return "app:" + projectID }
