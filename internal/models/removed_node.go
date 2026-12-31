package models

import "time"

// RemovedNode remembers a node that was removed. Its finished jobs, outages, graphs and deploys keep its ID, so
// they can be given to the same machine if it is added again (see nodes.RestoreHistory).
type RemovedNode struct {
	ID           string    `gorm:"primaryKey;size:36" json:"id"` // the ID it had
	Hostname     string    `gorm:"size:255;not null" json:"hostname"`
	OS           string    `gorm:"size:50" json:"os"`
	Architecture string    `gorm:"size:20" json:"architecture"`
	VPNIP        string    `gorm:"size:45" json:"vpn_ip"`
	AddedAt      time.Time `json:"added_at"`
	RemovedAt    time.Time `json:"removed_at"`
}
