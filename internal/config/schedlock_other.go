//go:build !linux

package config

// LockScheduler / TryLockScheduler are functional no-op stubs outside
// Linux: reconcile is disabled there (windows probe returns Unsupported,
// darwin's signal-only probe needs no coordination), so nothing needs
// the fence. acquired=true mirrors "nothing holds the lock" semantics.
func LockScheduler() (func(), error) { return func() {}, nil }

func TryLockScheduler() (func(), bool, error) { return func() {}, true, nil }
