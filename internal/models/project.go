// internal/models/project.go
package models

import (
	"fmt"
	"strings"
	"time"

	"gorm.io/gorm"
)

type Project struct {
	ID          string `gorm:"primaryKey;size:36" json:"id"`
	Name        string `gorm:"size:255;not null" json:"name"`
	Description string `gorm:"size:500" json:"description"`
	Domain      string `gorm:"size:255" json:"domain"`
	// RoutePath serves the project under this path of its domain ("/api/"),
	// with the path stripped before requests reach it. Empty means the whole
	// domain. Several projects can share a domain with different paths.
	RoutePath string `gorm:"size:255;not null;default:''" json:"route_path"`
	// Unique among projects that have one; projects made in the dashboard
	// have no repository.
	Repository   string   `gorm:"size:255;uniqueIndex:idx_projects_repository_set,where:repository <> ''" json:"repository"`
	NodeID       string   `gorm:"index;not null" json:"node_id"`
	ContainerID  string   `gorm:"index" json:"container_id"`
	DeploymentID string   `gorm:"index" json:"deployment_id"`
	Status       string   `gorm:"size:20;default:running" json:"status"`
	HealthStatus string   `gorm:"size:20;default:unknown" json:"health_status"`
	Image        string   `gorm:"size:255" json:"image"`
	Ports        []string `gorm:"serializer:json" json:"ports"`
	// AutoPort means the hub picks the node port; Ports then holds the
	// mapping it last chose. Projects without explicit ports are auto.
	AutoPort bool `gorm:"default:false" json:"auto_port"`
	// Pinned keeps the app on its node: failover and maintenance never move it
	// elsewhere. If the node goes down the app stays down until the node is back.
	// Moving it yourself (app set ... node=) still works.
	Pinned bool `gorm:"default:false" json:"pinned"`
	// Platforms are the platforms the image is built for ("linux/amd64", "linux/arm64"), learned from the agents'
	// deploy results. Empty means unknown, and then any node may be tried.
	Platforms []string `gorm:"serializer:json" json:"platforms"`
	// Emulate lets a node run an image built for another architecture under QEMU, slowly. Native nodes are still
	// preferred.
	Emulate bool `gorm:"default:false" json:"emulate"`
	// IncompatibleNodes are nodes where the image failed with an architecture mismatch although its platforms
	// were not reported, so they are not tried again.
	IncompatibleNodes []string       `gorm:"serializer:json" json:"incompatible_nodes"`
	EnvVars           SecretEnvVars  `gorm:"type:text" json:"env_vars"`
	Volumes           []string       `gorm:"serializer:json" json:"volumes"`
	Uptime            int64          `json:"uptime"`
	LastDeployed      time.Time      `json:"last_deployed"`
	CreatedAt         time.Time      `json:"created_at"`
	UpdatedAt         time.Time      `json:"updated_at"`
	DeletedAt         gorm.DeletedAt `gorm:"index" json:"-"`
}

func (Project) TableName() string {
	return "projects"
}

// DefaultPortMapping is used when a project has no ports configured: the
// container's port 8000 is published on the node's port 8000.
const DefaultPortMapping = "8000:8000"

// PortMappings returns the project's ports, or the default mapping when none
// are configured, so deploys, health checks and nginx all agree on one port.
func (p *Project) PortMappings() []string {
	if len(p.Ports) == 0 {
		return []string{DefaultPortMapping}
	}
	return p.Ports
}

// HostPort is the node port that traffic for the project is sent to: the host
// side of the first port mapping.
func (p *Project) HostPort() string {
	host, _, err := ParsePortMapping(p.PortMappings()[0])
	if err != nil {
		host, _, _ = ParsePortMapping(DefaultPortMapping)
	}
	return host
}

// Path returns the project's route path, "/" when it serves the whole domain.
func (p *Project) Path() string {
	if p.RoutePath == "" {
		return "/"
	}
	return p.RoutePath
}

// NormalizeArch maps the names architectures go by to Go's: "x86_64" is "amd64", "aarch64" is "arm64".
func NormalizeArch(a string) string {
	a = strings.ToLower(strings.TrimSpace(a))
	switch a {
	case "x86_64", "x86-64":
		return "amd64"
	case "aarch64":
		return "arm64"
	}
	return a
}

// PlatformArch is the architecture of a platform string ("linux/arm64/v8" is "arm64"), and "" for anything that is
// not a Linux platform (the "unknown/unknown" entries registries list for attestations).
func PlatformArch(platform string) string {
	parts := strings.Split(strings.TrimSpace(platform), "/")
	if len(parts) < 2 || parts[0] != "linux" {
		return ""
	}
	return NormalizeArch(parts[1])
}

// CleanPlatforms keeps the Linux platforms of list, without repeats, as "linux/<arch>".
func CleanPlatforms(list []string) []string {
	out := []string{}
	seen := map[string]bool{}
	for _, p := range list {
		a := PlatformArch(p)
		if a == "" || seen[a] {
			continue
		}
		seen[a] = true
		out = append(out, "linux/"+a)
	}
	return out
}

// PlatformsKnown reports whether the Hub knows which architectures the image is built for.
func (p *Project) PlatformsKnown() bool { return len(CleanPlatforms(p.Platforms)) > 0 }

// NativeOn reports whether the image runs natively on arch. It is true when the platforms or the node's
// architecture are unknown, since then nothing says it can't.
func (p *Project) NativeOn(arch string) bool {
	arch = NormalizeArch(arch)
	platforms := CleanPlatforms(p.Platforms)
	if arch == "" || len(platforms) == 0 {
		return true
	}
	for _, pl := range platforms {
		if PlatformArch(pl) == arch {
			return true
		}
	}
	return false
}

// CanRunOn reports whether node may be given the app: its image is native there, or emulation is allowed.
func (p *Project) CanRunOn(node *Node) bool {
	if p.NativeOn(node.Architecture) {
		return true
	}
	return p.Emulate
}

// ArchMismatchMessage explains why the image cannot go to node.
func (p *Project) ArchMismatchMessage(node *Node) string {
	if !p.PlatformsKnown() {
		return fmt.Sprintf("%s's image already failed on %s (%s) with an architecture mismatch; pick another node, or turn on emulation (app set %s emulate=true)",
			p.Name, node.Hostname, NormalizeArch(node.Architecture), p.Name)
	}
	return fmt.Sprintf("%s's image is %s only, and %s is %s; turn on emulation (app set %s emulate=true) to run it there anyway, or pick another node",
		p.Name, strings.Join(CleanPlatforms(p.Platforms), ", "), node.Hostname, NormalizeArch(node.Architecture), p.Name)
}
