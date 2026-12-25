package services

import (
	"fmt"
	"sort"
	"time"

	"github.com/asdl/hub/internal/models"
)

// Severities of a piece of advice, most urgent first.
const (
	AdviceCritical = "critical"
	AdviceWarn     = "warn"
	AdviceInfo     = "info"
)

// Advice is one recommendation about a machine, with the numbers behind it and what to do.
type Advice struct {
	Severity string `json:"severity"`
	Code     string `json:"code"` // stable id, e.g. "swap_full", for the dashboard and alerts
	Title    string `json:"title"`
	Detail   string `json:"detail"`
	Action   string `json:"action,omitempty"`
}

// Machine is what the rules look at: a node's last report, or the Hub server's own reading.
type Machine struct {
	Name        string
	Online      bool
	Maintenance bool
	Cores       int
	MemoryTotal int64
	MemoryUsed  int64
	DiskTotal   int64
	DiskUsed    int64
	Load1       float64
	Resources   *models.NodeResources
	IsHub       bool // the Hub server itself, which runs no apps for others
}

func pct(used, total int64) float64 {
	if total <= 0 {
		return 0
	}
	return float64(used) / float64(total) * 100
}

func fmtGB(b int64) string { return fmt.Sprintf("%.1f GB", float64(b)/(1<<30)) }

func rank(s string) int {
	switch s {
	case AdviceCritical:
		return 0
	case AdviceWarn:
		return 1
	}
	return 2
}

// AdviceFor applies the rules to one machine and returns what it should be told, most urgent first.
// peers are the other machines, used only to say where there is room.
func AdviceFor(m Machine, peers []Machine) []Advice {
	var out []Advice
	add := func(sev, code, title, detail, action string) {
		out = append(out, Advice{sev, code, title, detail, action})
	}
	if !m.Online && !m.IsHub {
		add(AdviceCritical, "offline", m.Name+" is offline", "No heartbeat. Apps pinned here are down; the rest fail over.", "Power it on or check its network, then look at `asdl-hub nodes` for the last outage.")
		return out
	}
	mem := pct(m.MemoryUsed, m.MemoryTotal)
	switch {
	case mem >= 90:
		add(AdviceCritical, "memory_high", fmt.Sprintf("Memory is %.0f%% used", mem), fmt.Sprintf("%s of %s in use.", fmtGB(m.MemoryUsed), fmtGB(m.MemoryTotal)), "Restart or move the biggest program below, or add RAM.")
	case mem >= 80:
		add(AdviceWarn, "memory_high", fmt.Sprintf("Memory is %.0f%% used", mem), fmt.Sprintf("%s of %s in use.", fmtGB(m.MemoryUsed), fmtGB(m.MemoryTotal)), "Keep an eye on the biggest program below.")
	}
	if m.IsHub && m.MemoryTotal > 0 && m.MemoryTotal < 2<<30 && mem >= 70 {
		add(AdviceWarn, "hub_small", "The Hub server has little RAM", fmt.Sprintf("%s total and %.0f%% used; the Hub, its database and nginx share it.", fmtGB(m.MemoryTotal), mem), "Keep other services off this server, or move it to a larger machine.")
	}
	if r := m.Resources; r != nil {
		if r.SwapTotal > 0 {
			sw := pct(r.SwapUsed, r.SwapTotal)
			switch {
			case sw >= 90:
				add(AdviceCritical, "swap_full", fmt.Sprintf("Swap is %.0f%% full", sw), fmt.Sprintf("%s of %s swapped out. New allocations will stall or be killed.", fmtGB(r.SwapUsed), fmtGB(r.SwapTotal)), "Free memory now: restart the program holding the most swap, or raise any memory cap that is forcing it to swap.")
			case sw >= 50:
				add(AdviceWarn, "swap_busy", fmt.Sprintf("Swap is %.0f%% used", sw), fmt.Sprintf("%s of %s swapped out.", fmtGB(r.SwapUsed), fmtGB(r.SwapTotal)), "Check the biggest program below for a leak.")
			}
		} else if mem >= 85 {
			add(AdviceWarn, "no_swap", "No swap and memory is tight", "A spike will kill processes (or hang the machine) instead of slowing it.", "Add a swapfile (a few GB, swappiness 10).")
		}
		switch {
		case r.IOPressure >= 30:
			add(AdviceCritical, "io_thrash", fmt.Sprintf("Disk stalls: tasks wait %.0f%% of the time", r.IOPressure), "The machine is spending its time waiting on disk (often swapping), so everything on it is slow.", "Reduce memory use (see swap), or move apps to a node with free RAM.")
		case r.IOPressure >= 10:
			add(AdviceWarn, "io_wait", fmt.Sprintf("Disk waits are high (%.0f%%)", r.IOPressure), "Tasks are stalling on disk part of the time.", "Check swap and the busiest program.")
		}
		if r.MemPressure >= 20 {
			add(AdviceWarn, "mem_stall", fmt.Sprintf("Memory pressure %.0f%%", r.MemPressure), "Tasks are waiting for memory to be freed.", "Free memory or lower the load on this machine.")
		}
		if len(r.TopProcs) > 0 && m.MemoryTotal > 0 {
			p := r.TopProcs[0]
			if share := pct(p.RSS+p.Swap, m.MemoryTotal); share >= 25 {
				add(AdviceInfo, "top_process", fmt.Sprintf("%s holds %.0f%% of RAM", p.Name, share), fmt.Sprintf("%d process(es): %s resident, %s swapped out.", p.Count, fmtGB(p.RSS), fmtGB(p.Swap)), "If it has been growing for days, restart it (a long-running browser is a common leak).")
			}
		}
	}
	if d := pct(m.DiskUsed, m.DiskTotal); d >= 90 {
		add(AdviceCritical, "disk_full", fmt.Sprintf("Disk is %.0f%% full", d), fmt.Sprintf("%s of %s used.", fmtGB(m.DiskUsed), fmtGB(m.DiskTotal)), "Free space: `docker image prune -a`, old backups, logs.")
	} else if d >= 80 {
		add(AdviceWarn, "disk_high", fmt.Sprintf("Disk is %.0f%% full", d), fmt.Sprintf("%s of %s used.", fmtGB(m.DiskUsed), fmtGB(m.DiskTotal)), "Plan a cleanup before it fills.")
	}
	if m.Cores > 0 {
		switch per := m.Load1 / float64(m.Cores); {
		case per >= 2:
			add(AdviceCritical, "load_high", fmt.Sprintf("Load is %.1f on %d cores", m.Load1, m.Cores), "Far more runnable (or I/O-blocked) tasks than cores.", "If I/O pressure is also high this is thrashing, not CPU.")
		case per >= 1:
			add(AdviceWarn, "load_high", fmt.Sprintf("Load is %.1f on %d cores", m.Load1, m.Cores), "More runnable tasks than cores.", "")
		}
	}
	if !m.IsHub && !m.Maintenance && mem < 50 && pct(m.DiskUsed, m.DiskTotal) < 80 && m.Cores > 0 && m.Load1/float64(m.Cores) < 0.5 {
		for _, p := range peers {
			if p.Online && !p.IsHub && (pct(p.MemoryUsed, p.MemoryTotal) >= 85 || (p.Resources != nil && p.Resources.IOPressure >= 30)) {
				add(AdviceInfo, "has_room", m.Name+" has room", fmt.Sprintf("%.0f%% memory, load %.1f on %d cores, while %s is under strain.", mem, m.Load1, m.Cores, p.Name), "Move an app here: `asdl-hub move <app> "+m.Name+"`.")
				break
			}
		}
	}
	if m.Resources != nil && !m.Resources.At.IsZero() && time.Since(m.Resources.At) > 15*time.Minute && m.Online {
		add(AdviceInfo, "stale_report", "Resource report is old", "The agent has not sent swap and pressure numbers lately.", "Update the agent.")
	}
	sort.SliceStable(out, func(i, j int) bool { return rank(out[i].Severity) < rank(out[j].Severity) })
	return out
}

// MachineFromNode adapts a node to what the rules read.
func MachineFromNode(n models.Node) Machine {
	return Machine{Name: n.Hostname, Online: n.Online, Maintenance: n.Maintenance, Cores: n.CPU,
		MemoryTotal: n.MemoryTotal, MemoryUsed: n.MemoryUsed, DiskTotal: n.DiskTotal, DiskUsed: n.DiskUsed,
		Load1: n.LoadAvg1, Resources: n.Resources}
}

// MachineFromHost adapts the Hub server's own reading.
func MachineFromHost(h HostStats) Machine {
	r := h.Resources
	return Machine{Name: "Hub server", Online: true, Cores: h.CPUCores, MemoryTotal: h.MemoryTotal, MemoryUsed: h.MemoryUsed,
		DiskTotal: h.DiskTotal, DiskUsed: h.DiskUsed, Load1: h.Load1, Resources: &r, IsHub: true}
}
