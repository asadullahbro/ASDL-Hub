package models

import "time"

// HubBackup is one encrypted copy of the whole Hub (see package hubbackup).
type HubBackup struct {
	Name       string       `gorm:"primaryKey;size:80" json:"name"`
	CreatedAt  time.Time    `json:"created_at"`
	SizeBytes  int64        `json:"size_bytes"`
	SHA256     string       `gorm:"size:64" json:"sha256"`
	KeyID      string       `gorm:"size:16" json:"key_id"` // the recovery key that opens it
	HubVersion string       `gorm:"size:40" json:"hub_version"`
	Copies     []BackupCopy `gorm:"serializer:json;type:text" json:"copies"`
	Alerted    bool         `json:"-"` // said that copies are missing
}

// BackupCopy is a backup on one node.
type BackupCopy struct {
	NodeID string    `json:"node_id"`
	JobID  string    `json:"job_id"`
	Status string    `json:"status"`
	Error  string    `json:"error,omitempty"`
	At     time.Time `json:"at"`
}

const (
	BackupCopySending = "sending"
	BackupCopyStored  = "stored" // the node read it back and its checksum was right
	BackupCopyFailed  = "failed"
)

// HubBackupConfig is the one row of backup settings. It has what is needed to make backups, not to open them.
type HubBackupConfig struct {
	ID        uint            `gorm:"primaryKey"`
	Recipient string          `gorm:"size:100"`
	Proof     EncryptedString `gorm:"type:text"`
	Nodes     []string        `gorm:"serializer:json;type:text"`
	KeyAt     time.Time
	LastError string `gorm:"type:text"` // why the last try failed; empty after a good one
	AlertedAt time.Time
}
