//go:build windows

package config

import "os"

// inodeOf is unavailable on Windows: there is no procfs lock table to
// compare against, so lock ownership falls back to the mutex-based probe.
func inodeOf(os.FileInfo) (uint64, bool) { return 0, false }
