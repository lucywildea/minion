//go:build windows

package minion

// lockHolderPids is unavailable without procfs; callers fall back to
// lifetime-lock ownership plus a live pid record.
func lockHolderPids() []int {
	return nil
}
