package models

import (
	"time"

	"github.com/asdl/hub/internal/pluginsdk"
)

// HubPlugin is a plugin an admin installed on the Hub itself (not one attached to an app; see ProjectPlugin).
type HubPlugin struct {
	ID       string             `gorm:"primaryKey;size:30"`
	Manifest pluginsdk.Manifest `gorm:"serializer:json;type:text"`
	// File is its program in the plugins folder; SHA256 is checked every time it starts.
	File    string `gorm:"size:200;not null"`
	SHA256  string `gorm:"size:64;not null"`
	Enabled bool   `gorm:"not null"`
	// Settings are what the admin filled in, State what the plugin wants remembered with them.
	Settings    SecretEnvVars `gorm:"type:text"`
	State       SecretEnvVars `gorm:"type:text"`
	InstalledAt time.Time
}
