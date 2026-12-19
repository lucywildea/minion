//go:build windows

package config

import (
	"fmt"
	"hash/fnv"
	"os"
	"syscall"
	"unsafe"
)

// Windows has no flock, so the daemon lifetime lock uses a kernel mutex —
// a named object that exists exactly as long as a process holds a handle
// to it. Two schedulers contend on the same name; the second CreateMutex
// reports ERROR_ALREADY_EXISTS. When the holder dies (even TerminateProcess)
// the kernel destroys the mutex, so stale state can never masquerade as a
// live owner. Scheduler coordination for flag writes still degrades to
// probe-based fallbacks: TryLockScheduler is a no-op grant here, and the
// daemon mutex is what prevents twin masters.

const (
	errorAlreadyExists = syscall.Errno(183)
	synchronize        = 0x00100000
)

var (
	kernel32           = syscall.NewLazyDLL("kernel32.dll")
	procCreateMutexW   = kernel32.NewProc("CreateMutexW")
	procOpenMutexW     = kernel32.NewProc("OpenMutexW")
	procReleaseMutex   = kernel32.NewProc("ReleaseMutex")
	daemonMutexHandle  syscall.Handle
	daemonMutexNamePtr *uint16
)

func daemonMutexName() *uint16 {
	if daemonMutexNamePtr != nil {
		return daemonMutexNamePtr
	}
	h := fnv.New32a()
	_, _ = h.Write([]byte(DaemonLockPath))
	daemonMutexNamePtr, _ = syscall.UTF16PtrFromString(fmt.Sprintf("Local\\minion-scheduler-%08x", h.Sum32()))
	return daemonMutexNamePtr
}

// LockScheduler and TryLockScheduler degrade to a no-op grant on Windows:
// there is no file-lock primitive, and the daemon mutex below is the
// single-instance authority.
func LockScheduler() (func(), error) { return func() {}, nil }

func TryLockScheduler() (func(), bool, error) { return func() {}, true, nil }

// TryAcquireDaemonLock takes the named-mutex lifetime lock. acquired=false
// means another live process (a serving master) already holds it.
func TryAcquireDaemonLock() (bool, error) {
	h, _, e := procCreateMutexW.Call(0, 0, uintptr(unsafe.Pointer(daemonMutexName())))
	if h == 0 {
		return false, fmt.Errorf("CreateMutex: %v", e)
	}
	if errno, ok := e.(syscall.Errno); ok && errno == errorAlreadyExists {
		syscall.CloseHandle(syscall.Handle(h))
		return false, nil
	}
	daemonMutexHandle = syscall.Handle(h)
	return true, nil
}

// ReleaseDaemonLock drops the lifetime mutex early (normal idle shutdown).
func ReleaseDaemonLock() bool {
	if daemonMutexHandle == 0 {
		return false
	}
	_, _, _ = procReleaseMutex.Call(uintptr(daemonMutexHandle))
	syscall.CloseHandle(daemonMutexHandle)
	daemonMutexHandle = 0
	return true
}

// DaemonLockHeld reports whether any live process currently owns the
// scheduler mutex (probed via OpenMutex, which requires it to exist).
func DaemonLockHeld() bool {
	h, _, _ := procOpenMutexW.Call(synchronize, 0, uintptr(unsafe.Pointer(daemonMutexName())))
	if h == 0 {
		return false
	}
	syscall.CloseHandle(syscall.Handle(h))
	return true
}

// DaemonLockOwned is the definite grade of "held" on Windows: the named
// mutex exists and can be opened. Open failure is genuine evidence of
// absence here (mutexes are kernel objects, not files that can go
// unreadable), so it maps directly to the unix semantics.
func DaemonLockOwned() bool {
	return DaemonLockHeld()
}

// LockSchedulerFile / TryLockSchedulerFile: Windows scheduler
// coordination already degrades to a no-op grant (see TryLockScheduler),
// and handle inheritance for a fence is unsupported there. nil means
// "no fence on this platform".
func LockSchedulerFile() (*os.File, error) { return nil, nil }

func TryLockSchedulerFile() (*os.File, bool, error) { return nil, true, nil }
