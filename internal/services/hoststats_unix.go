//go:build !windows

package services

import "syscall"

// diskUsage is the total and used bytes of the filesystem holding path; zeros if it cannot be read.
func diskUsage(path string) (total, used int64) {
	var st syscall.Statfs_t
	if syscall.Statfs(path, &st) != nil {
		return 0, 0
	}
	total = int64(st.Blocks) * int64(st.Bsize)
	return total, total - int64(st.Bavail)*int64(st.Bsize)
}
