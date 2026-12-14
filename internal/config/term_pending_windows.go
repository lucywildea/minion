//go:build windows

package config

// DaemonTerminationPending: no signal-pending visibility on Windows;
// retirement there is a taskkill after which the process is simply gone.
func DaemonTerminationPending() bool { return false }
