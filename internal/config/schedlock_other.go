//go:build !linux

package config

// LockScheduler is a no-op outside Linux: reconcile is disabled there, so
// nothing needs coordination.
func LockScheduler() (func(), error) {
	return func() {}, nil
}
