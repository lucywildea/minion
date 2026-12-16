//go:build windows

package config

import "os"

// fileID is unavailable on Windows: there is no procfs lock table to
// compare against, so lock ownership falls back to the mutex-based probe.
func fileID(os.FileInfo) (dev, ino uint64, ok bool) { return 0, 0, false }

func deviceNumbers(uint64) (uint64, uint64) { return 0, 0 }
