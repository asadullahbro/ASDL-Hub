//go:build windows

package services

// diskUsage is not available on Windows (the Hub server runs on Linux; this only keeps the CLI building).
func diskUsage(string) (total, used int64) { return 0, 0 }
