package cli

import (
	"fmt"
	"strings"
)

type adviceItem struct {
	Severity string `json:"severity"`
	Code     string `json:"code"`
	Title    string `json:"title"`
	Detail   string `json:"detail"`
	Action   string `json:"action"`
}

type adviceReport struct {
	Hub struct {
		Stats struct {
			MemoryTotal int64   `json:"memory_total"`
			MemoryUsed  int64   `json:"memory_used"`
			DiskTotal   int64   `json:"disk_total"`
			DiskUsed    int64   `json:"disk_used"`
			CPUCores    int     `json:"cpu_cores"`
			Load1       float64 `json:"load_1"`
			Resources   struct {
				SwapTotal  int64   `json:"swap_total"`
				SwapUsed   int64   `json:"swap_used"`
				IOPressure float64 `json:"io_pressure"`
			} `json:"resources"`
		} `json:"stats"`
		Advice []adviceItem `json:"advice"`
	} `json:"hub"`
	Nodes []struct {
		Name   string       `json:"name"`
		Online bool         `json:"online"`
		Advice []adviceItem `json:"advice"`
	} `json:"nodes"`
}

// advice prints what each machine, the Hub server first, should be told about its resources (GET /advice).
func (e *env) advice(c *client) error {
	var r adviceReport
	if err := c.do("GET", "/advice", nil, &r); err != nil {
		return fmt.Errorf("the Hub does not offer advice (needs v0.28.0 or newer): %w", err)
	}
	if e.json {
		return e.printJSON(r)
	}
	s := r.Hub.Stats
	fmt.Fprintf(e.out, "Hub server   memory %s/%s GB, swap %s/%s GB, disk %s/%s GB, load %.1f on %d cores, I/O stall %.0f%%\n",
		gb(s.MemoryUsed), gb(s.MemoryTotal), gb(s.Resources.SwapUsed), gb(s.Resources.SwapTotal), gb(s.DiskUsed), gb(s.DiskTotal), s.Load1, s.CPUCores, s.Resources.IOPressure)
	printAdvice(e, r.Hub.Advice)
	for _, n := range r.Nodes {
		state := "online"
		if !n.Online {
			state = "offline"
		}
		fmt.Fprintf(e.out, "\n%s (%s)\n", n.Name, state)
		printAdvice(e, n.Advice)
	}
	return nil
}

func printAdvice(e *env, list []adviceItem) {
	if len(list) == 0 {
		fmt.Fprintln(e.out, "  ok: nothing to do")
		return
	}
	for _, a := range list {
		fmt.Fprintf(e.out, "  %-8s %s\n", strings.ToUpper(a.Severity), a.Title)
		if a.Detail != "" {
			fmt.Fprintf(e.out, "           %s\n", a.Detail)
		}
		if a.Action != "" {
			fmt.Fprintf(e.out, "           -> %s\n", a.Action)
		}
	}
}
