package models

import "time"

// MCPToken lets an AI assistant use the Hub's MCP endpoint with a limited set of tools. Only the SHA-256 of the token
// is stored, so it can be shown once, when it is made, and never again.
type MCPToken struct {
	ID        string `gorm:"primaryKey;size:36" json:"id"`
	Name      string `gorm:"uniqueIndex;size:50;not null" json:"name"`
	TokenHash string `gorm:"uniqueIndex;size:64;not null" json:"-"`
	// Scopes is a comma separated list (read, logs, restart, deploy, maintenance, move).
	Scopes string `gorm:"type:text;not null" json:"scopes"`
	// Apps limits the token to these apps (comma separated names); empty means every app.
	Apps       string     `gorm:"type:text;not null;default:''" json:"apps"`
	ExpiresAt  *time.Time `json:"expires_at"`
	CreatedBy  string     `gorm:"size:50;not null;default:''" json:"created_by"`
	CreatedAt  time.Time  `json:"created_at"`
	LastUsedAt *time.Time `json:"last_used_at"`
	Calls      int64      `gorm:"not null;default:0" json:"calls"`
	RevokedAt  *time.Time `json:"revoked_at"`
}
