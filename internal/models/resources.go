package models

import "time"

// ProcessUse is what one program (all processes with the same name) holds on a machine.
type ProcessUse struct {
	Name  string `json:"name"`
	Count int    `json:"count"`
	RSS   int64  `json:"rss"`  // resident memory in bytes
	Swap  int64  `json:"swap"` // bytes pushed out to swap
}

// NodeResources is the extra picture of a machine that a plain CPU/memory/disk reading does not show: swap,
// how long things wait for memory and disk (Linux pressure stall information), and the biggest programs.
// Agents from v2026.12 send it with each heartbeat; older ones leave it empty.
type NodeResources struct {
	SwapTotal int64 `json:"swap_total"`
	SwapUsed  int64 `json:"swap_used"`
	// MemPressure and IOPressure are the share of the last 10 seconds that tasks stalled waiting for memory or
	// disk ("some" for memory, "full" for I/O), 0 to 100. -1: the kernel does not report it.
	MemPressure float64      `json:"mem_pressure"`
	IOPressure  float64      `json:"io_pressure"`
	TopProcs    []ProcessUse `json:"top_procs"`
	At          time.Time    `json:"at"`
}
