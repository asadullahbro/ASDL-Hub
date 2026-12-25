package services

import (
	"bufio"
	"os"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/asdl/hub/internal/models"
)

// HostStats is one reading of the machine the code runs on, read from /proc. The Hub uses it to describe
// its own server (which is not a node), and the node agent has a copy of the same reading for heartbeats.
type HostStats struct {
	Hostname    string               `json:"hostname"`
	CPUCores    int                  `json:"cpu_cores"`
	MemoryTotal int64                `json:"memory_total"`
	MemoryUsed  int64                `json:"memory_used"` // total minus available, so cache does not count
	DiskTotal   int64                `json:"disk_total"`
	DiskUsed    int64                `json:"disk_used"`
	Load1       float64              `json:"load_1"`
	Load5       float64              `json:"load_5"`
	Load15      float64              `json:"load_15"`
	UptimeSecs  int64                `json:"uptime"`
	Resources   models.NodeResources `json:"resources"`
}

// parseMeminfo returns total, available, swap total and swap free, in bytes, from /proc/meminfo text.
func parseMeminfo(text string) (total, avail, swapTotal, swapFree int64) {
	sc := bufio.NewScanner(strings.NewReader(text))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) < 2 {
			continue
		}
		kb, err := strconv.ParseInt(f[1], 10, 64)
		if err != nil {
			continue
		}
		switch f[0] {
		case "MemTotal:":
			total = kb * 1024
		case "MemAvailable:":
			avail = kb * 1024
		case "SwapTotal:":
			swapTotal = kb * 1024
		case "SwapFree:":
			swapFree = kb * 1024
		}
	}
	return
}

// parsePSI returns the avg10 value of the "some" or "full" line of a /proc/pressure file, or -1.
func parsePSI(text, kind string) float64 {
	for _, line := range strings.Split(text, "\n") {
		f := strings.Fields(line)
		if len(f) < 2 || f[0] != kind {
			continue
		}
		for _, kv := range f[1:] {
			if v, ok := strings.CutPrefix(kv, "avg10="); ok {
				if x, err := strconv.ParseFloat(v, 64); err == nil {
					return x
				}
			}
		}
	}
	return -1
}

// parseLoadavg returns the three load averages from /proc/loadavg text.
func parseLoadavg(text string) (l1, l5, l15 float64) {
	f := strings.Fields(text)
	if len(f) < 3 {
		return
	}
	l1, _ = strconv.ParseFloat(f[0], 64)
	l5, _ = strconv.ParseFloat(f[1], 64)
	l15, _ = strconv.ParseFloat(f[2], 64)
	return
}

// statusKB reads one "Key:   123 kB" value, in bytes, from a /proc/<pid>/status text.
func statusKB(text, key string) int64 {
	for _, line := range strings.Split(text, "\n") {
		if rest, ok := strings.CutPrefix(line, key+":"); ok {
			f := strings.Fields(rest)
			if len(f) > 0 {
				kb, _ := strconv.ParseInt(f[0], 10, 64)
				return kb * 1024
			}
		}
	}
	return 0
}

// topProcesses groups processes by name and returns the n using the most memory (resident plus swapped out).
func topProcesses(procDir string, n int) []models.ProcessUse {
	entries, err := os.ReadDir(procDir)
	if err != nil {
		return nil
	}
	byName := map[string]*models.ProcessUse{}
	for _, e := range entries {
		if _, err := strconv.Atoi(e.Name()); err != nil {
			continue
		}
		b, err := os.ReadFile(procDir + "/" + e.Name() + "/status")
		if err != nil {
			continue
		}
		text := string(b)
		name := ""
		if rest, ok := strings.CutPrefix(strings.SplitN(text, "\n", 2)[0], "Name:"); ok {
			name = strings.TrimSpace(rest)
		}
		// RssAnon is the process's own (anonymous) resident memory. VmRSS also counts file-backed and shared pages,
		// which every process of a program (a browser has dozens) counts again, so its sum overshoots real use.
		rss, swap := statusKB(text, "RssAnon"), statusKB(text, "VmSwap")
		if rss == 0 {
			rss = statusKB(text, "VmRSS") // kernels before 4.5 have no RssAnon
		}
		if name == "" || (rss == 0 && swap == 0) {
			continue
		}
		u := byName[name]
		if u == nil {
			u = &models.ProcessUse{Name: name}
			byName[name] = u
		}
		u.Count++
		u.RSS += rss
		u.Swap += swap
	}
	out := make([]models.ProcessUse, 0, len(byName))
	for _, u := range byName {
		out = append(out, *u)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].RSS+out[i].Swap > out[j].RSS+out[j].Swap })
	if len(out) > n {
		out = out[:n]
	}
	return out
}

func readProc(path string) string {
	b, _ := os.ReadFile(path)
	return string(b)
}

// CollectHostStats reads the machine it runs on. Anything the system does not provide stays zero (or -1 for
// pressure); it never fails, so a missing /proc file only means a thinner report.
func CollectHostStats() HostStats {
	h := HostStats{CPUCores: runtime.NumCPU()}
	h.Hostname, _ = os.Hostname()
	total, avail, swapTotal, swapFree := parseMeminfo(readProc("/proc/meminfo"))
	h.MemoryTotal, h.MemoryUsed = total, total-avail
	h.Load1, h.Load5, h.Load15 = parseLoadavg(readProc("/proc/loadavg"))
	if f := strings.Fields(readProc("/proc/uptime")); len(f) > 0 {
		if s, err := strconv.ParseFloat(f[0], 64); err == nil {
			h.UptimeSecs = int64(s)
		}
	}
	h.DiskTotal, h.DiskUsed = diskUsage("/")
	h.Resources = models.NodeResources{
		SwapTotal:   swapTotal,
		SwapUsed:    swapTotal - swapFree,
		MemPressure: parsePSI(readProc("/proc/pressure/memory"), "some"),
		IOPressure:  parsePSI(readProc("/proc/pressure/io"), "full"),
		TopProcs:    topProcesses("/proc", 5),
		At:          time.Now(),
	}
	return h
}
