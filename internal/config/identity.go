package config

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

// Process identity for this state directory is decided by the FILES a
// process holds open, never by a path prefix, a HOME variable or the
// binary's name. A path comparison cannot see through a symlinked state
// directory (kernel descriptor paths land under the target), and a name or
// prefix test cannot tell a scheduler from an unrelated service that merely
// logs into the same tree (`rclone serve http`, `tail -f minion.log`).
//
// Holding a FILE is not holding its LOCK: a reader that merely has
// daemon.lock open is not a scheduler and must never be signalled or
// allowed to suppress a boot. The lifetime lock is therefore corroborated
// against /proc/locks, where the kernel names the pid that owns the flock.
//
// The three predicates every caller needs are deliberately separate:
//
//	member     — holds at least one of this state directory's files;
//	serving    — owns this directory's lifetime flock, or (record-less
//	             legacy daemon) holds the database while running a serving
//	             subcommand;
//	signalable — serving, or procfs is unavailable and the record names
//	             this installation's own acknowledged generation.
//
// An unreadable descriptor table is absence of evidence, never evidence of
// absence: callers treat it as "not a member" only for actions whose own
// arbitration (the lifetime lock) can still refuse safely.

// procRoot is the procfs mount point. It is a variable so that simulated
// limited-platform builds can redirect it to a nonexistent tree and
// exercise the signal/record fallbacks, which are otherwise reachable only
// on darwin and windows.
var procRoot = "/proc"

// ProcRoot returns the procfs mount point this build reads. The boot-time
// record and the lock table must use the same root as the identity probe,
// or a simulated limited-platform build would half-observe procfs.
func ProcRoot() string { return procRoot }

// resourceKind names one of the files a scheduler of this state directory
// necessarily opens.
type resourceKind int

const (
	// resourceLifetime is the daemon lifetime lock.
	resourceLifetime resourceKind = iota
	// resourceScheduler is the short-lived transition fence.
	resourceScheduler
	// resourceDatabase is the state database (and its WAL sidecars).
	resourceDatabase
)

type stateResource struct {
	path string
	kind resourceKind
}

// stateResources lists the exact files that constitute ownership evidence.
// Deliberately excludes logs, masks, YAML and every other file that an
// unrelated process may legitimately hold open inside the state tree.
func stateResources() []stateResource {
	return []stateResource{
		{DaemonLockPath, resourceLifetime},
		{SchedLockPath, resourceScheduler},
		{DBPath, resourceDatabase},
		{DBPath + "-wal", resourceDatabase},
		{DBPath + "-shm", resourceDatabase},
	}
}

// resourceBaseNames is the set of file names that can appear in an fd link
// for one of the resources above. Used only as a cheap pre-filter: a
// matching name is then confirmed by inode, so a stray minion.db elsewhere
// in the filesystem can never be mistaken for this directory's database.
func resourceBaseNames() map[string]bool {
	names := make(map[string]bool, 5)
	for _, r := range stateResources() {
		names[filepath.Base(r.path)] = true
	}
	return names
}

// resolvedPath returns the real path of a file or of its parent directory.
// This is the fallback used when a resource cannot be stat'ed, so a kernel
// descriptor path can still be matched exactly — after symlinks are
// resolved, a path comparison is exact, not a prefix test.
func resolvedPath(p string) string {
	if real, err := filepath.EvalSymlinks(p); err == nil {
		return real
	}
	if dir, err := filepath.EvalSymlinks(filepath.Dir(p)); err == nil {
		return filepath.Join(dir, filepath.Base(p))
	}
	return filepath.Clean(p)
}

// openResourceKinds reports which of this state directory's resources pid
// holds open. readable is false when the descriptor table cannot be
// inspected at all (no procfs, or a permission wall): the caller must treat
// that as unknown, never as proof the process holds nothing.
func openResourceKinds(pid int) (kinds map[resourceKind]bool, readable bool) {
	kinds = make(map[resourceKind]bool, 3)
	if pid <= 0 || pid == os.Getpid() {
		return kinds, false
	}
	fdDir := filepath.Join(procRoot, strconv.Itoa(pid), "fd")
	entries, err := os.ReadDir(fdDir)
	if err != nil {
		return kinds, false
	}

	type target struct {
		kind resourceKind
		real string
		fi   os.FileInfo
	}
	resources := stateResources()
	targets := make([]target, 0, len(resources))
	for _, r := range resources {
		t := target{kind: r.kind, real: resolvedPath(r.path)}
		if fi, serr := os.Stat(r.path); serr == nil {
			t.fi = fi
		}
		targets = append(targets, t)
	}
	names := resourceBaseNames()

	for _, e := range entries {
		fdPath := filepath.Join(fdDir, e.Name())
		link, lerr := os.Readlink(fdPath)
		if lerr != nil {
			continue
		}
		link = strings.TrimSuffix(link, " (deleted)")
		if !names[filepath.Base(link)] {
			continue
		}
		var st os.FileInfo
		if fi, serr := os.Stat(fdPath); serr == nil {
			st = fi
		}
		for _, t := range targets {
			if st != nil && t.fi != nil {
				// Both inodes are readable: this is authoritative, and a
				// same-named file elsewhere can never match.
				if os.SameFile(st, t.fi) {
					kinds[t.kind] = true
					break
				}
				continue
			}
			// No inode evidence on one side (an unreadable or unlinked
			// resource file, a descriptor whose target cannot be
			// stat'ed): compare fully resolved paths, which is exact —
			// never a prefix test.
			if resolvedPath(link) == t.real {
				kinds[t.kind] = true
				break
			}
		}
	}
	return kinds, true
}

// LockHolderPids returns the pids that own an EXCLUSIVE flock on path
// according to /proc/locks. known is false when the table or the file
// cannot be read — "no evidence", never "nobody holds it".
//
// The comparison is device + inode + mode: matching the inode alone can hit
// a different filesystem's file, and matching a shared lock would treat a
// reader as an owner.
func LockHolderPids(path string) (pids []int, known bool) {
	raw, err := os.ReadFile(filepath.Join(procRoot, "locks"))
	if err != nil {
		return nil, false
	}
	fi, err := os.Stat(path)
	if err != nil {
		return nil, false
	}
	dev, ino, ok := fileID(fi)
	if !ok {
		return nil, false
	}
	wantMajor, wantMinor := deviceNumbers(dev)
	seen := make(map[int]bool, 2)
	for _, line := range strings.Split(string(raw), "\n") {
		f := strings.Fields(line)
		// <id>: FLOCK ADVISORY WRITE <pid> <maj>:<min>:<inode> <start> <end>
		// maj/min are hexadecimal; the inode is decimal.
		if len(f) < 6 || (f[1] != "FLOCK" && f[1] != "OFDLCK") || f[3] != "WRITE" {
			continue
		}
		parts := strings.Split(f[5], ":")
		if len(parts) != 3 {
			continue
		}
		major, merr := strconv.ParseUint(parts[0], 16, 32)
		minor, nerr := strconv.ParseUint(parts[1], 16, 32)
		got, perr := strconv.ParseUint(parts[2], 10, 64)
		if merr != nil || nerr != nil || perr != nil {
			continue
		}
		if major != wantMajor || minor != wantMinor || got != ino {
			continue
		}
		pid, perr := strconv.Atoi(f[4])
		if perr == nil && pid > 0 && !seen[pid] {
			seen[pid] = true
			pids = append(pids, pid)
		}
	}
	return pids, true
}

// lockHeldBy reports whether pid owns the flock on path. Unknown evidence
// is false: this answer authorizes signalling and skipping a boot, so it
// must be positive.
func lockHeldBy(path string, pid int) bool {
	pids, known := LockHolderPids(path)
	if !known {
		return false
	}
	for _, p := range pids {
		if p == pid {
			return true
		}
	}
	return false
}

// lifetimeLockHeld reports whether ANY process owns the lifetime flock,
// including when the lock file itself cannot be opened: a permission wall
// makes the flock probe uncertain, but /proc/locks still names the owner.
func lifetimeLockHeld() bool {
	if DaemonLockOwned() {
		return true
	}
	pids, known := LockHolderPids(DaemonLockPath)
	return known && len(pids) > 0
}

// servingCommand reports whether pid's command line names a scheduler
// subcommand: a `run` with NO positional argument (bare `run` and
// `run --detach=false` are both the daemon), or `daemon`/`serve`. A
// `run <schedule>` is a one-shot client and is never a scheduler.
// Corroborated by the database handle by the caller, so `rclone serve http`
// (a different program, different files) can never match.
func servingCommand(pid int) bool {
	raw, err := os.ReadFile(filepath.Join(procRoot, strconv.Itoa(pid), "cmdline"))
	if err != nil || len(raw) == 0 {
		return false
	}
	args := strings.Split(strings.TrimRight(string(raw), "\x00"), "\x00")
	if len(args) < 2 {
		return false
	}
	verb := ""
	positionals := 0
	for _, a := range args[1:] {
		if strings.HasPrefix(a, "-") {
			continue
		}
		if verb == "" {
			verb = a
			continue
		}
		positionals++
	}
	switch verb {
	case "run":
		// Flags choose foreground/detached, not the role: only a schedule
		// argument turns the process into a one-shot client.
		return positionals == 0
	case "daemon", "serve":
		return positionals == 0
	}
	return false
}

// ProcessRole classifies a live process relative to THIS state directory.
type ProcessRole int

const (
	RoleUnknown ProcessRole = iota
	RoleClient
	RoleServer
)

// procfsAvailable reports whether process descriptors are observable on
// this platform (a readable self stat implies a usable /proc).
func procfsAvailable() bool {
	_, _, status := procBootTime(os.Getpid())
	return status != procReadError
}

// classifyForHome inspects pid and decides whether it belongs to this
// state directory, and whether it is a serving scheduler or a client.
//
// Membership is decided by the files the process holds open; serving
// requires the lifetime FLOCK (verified against /proc/locks, so an open
// descriptor is not enough) or — for a legacy daemon that predates the lock
// — the database handle plus a serving subcommand.
func classifyForHome(pid int) (ProcessRole, bool) {
	kinds, readable := openResourceKinds(pid)
	if !readable || len(kinds) == 0 {
		return RoleUnknown, false
	}
	if lockHeldBy(DaemonLockPath, pid) {
		return RoleServer, true
	}
	if kinds[resourceDatabase] && servingCommand(pid) {
		return RoleServer, true
	}
	return RoleClient, true
}

// HomeScanResult is the outcome of looking for servers of this state
// directory.
type HomeScanResult int

const (
	// HomeScanInconclusive: at least one process serving this state
	// directory exists that could not be classified. Absence of proof is
	// not proof of absence — no destructive decision may rest on this.
	HomeScanInconclusive HomeScanResult = iota
	HomeScanNoServer
	HomeScanServer
)

// scanHomeServers looks for serving schedulers of THIS state directory in
// /proc.
func scanHomeServers() HomeScanResult {
	entries, err := os.ReadDir(procRoot)
	if err != nil {
		return HomeScanInconclusive
	}
	result := HomeScanNoServer
	self := os.Getpid()
	for _, e := range entries {
		pid, perr := strconv.Atoi(e.Name())
		if perr != nil || pid == self || pid == os.Getppid() {
			continue
		}
		role, ours := classifyForHome(pid)
		if !ours {
			continue
		}
		switch role {
		case RoleServer:
			return HomeScanServer
		case RoleClient:
			// An open TUI or a one-shot CLI in this directory is not a
			// serving scheduler and must not block repair — treating
			// clients as "inconclusive" kept a dead generation's rows
			// alive and let the next boot resurrect them.
		default:
			result = HomeScanInconclusive
		}
	}
	return result
}

// minionServesHome reports whether pid is a serving scheduler for THIS
// state directory.
func minionServesHome(pid int) bool {
	role, ours := classifyForHome(pid)
	return ours && role == RoleServer
}

// ServingSchedulerForHome reports whether any live process is serving THIS
// state directory (role-aware: clients never count).
func ServingSchedulerForHome() bool { return scanHomeServers() == HomeScanServer }

// ProcessServesThisHome reports whether pid is a serving scheduler for this
// state directory (file ownership plus a verified flock or serving
// subcommand).
func ProcessServesThisHome(pid int) bool { return minionServesHome(pid) }

// ProcessBelongsToHome reports whether pid holds any of this state
// directory's files, regardless of role. Signalling decisions use the
// stricter SignalAuthorityFor: membership alone is not permission.
func ProcessBelongsToHome(pid int) bool {
	kinds, readable := openResourceKinds(pid)
	return readable && len(kinds) > 0
}

// SignalAuthority is the answer to "may `down` signal this pid?".
type SignalAuthority int

const (
	// SignalRefused: readable evidence says pid is not a serving scheduler
	// of this state directory. It must not be signalled and its PID record
	// must be preserved.
	SignalRefused SignalAuthority = iota
	// SignalAllowed: pid provably serves this state directory.
	SignalAllowed
	// SignalUnverified: the platform cannot show descriptor ownership
	// (no procfs). The caller must fall back to record evidence.
	SignalUnverified
)

// SignalAuthorityFor decides whether a signal may be delivered to pid. The
// evidence is positive: owning this directory's lifetime flock, or (legacy)
// holding its database while running a serving subcommand. A reader that
// merely has a lock or log FILE open is refused, and so is a record copied
// from another installation.
func SignalAuthorityFor(pid int) (SignalAuthority, string) {
	if pid <= 0 || pid == os.Getpid() {
		return SignalRefused, "the record does not name another process"
	}
	if runtime.GOOS != "linux" {
		// Darwin/Windows have no per-descriptor ownership table; the
		// recorded (pid, boot time) pair is the caller's best evidence.
		return SignalUnverified, "descriptor ownership is not observable on this platform"
	}
	kinds, readable := openResourceKinds(pid)
	if !readable {
		return SignalUnverified, "descriptor ownership is not observable here"
	}
	if lockHeldBy(DaemonLockPath, pid) {
		return SignalAllowed, ""
	}
	if kinds[resourceDatabase] && servingCommand(pid) {
		return SignalAllowed, ""
	}
	return SignalRefused, "it does not serve this state directory (no lifetime lock, no scheduler command)"
}

// StopRequestPath is where an unverified `down` asks the scheduler holding
// the lifetime lock to stop itself. It exists for platforms where this
// build cannot prove WHICH process owns the lock: contending on the lock
// proves only that somebody holds it, so the CLI must not signal the pid it
// read from a record. It asks the owner instead.
func StopRequestPath() string {
	return filepath.Join(filepath.Dir(DaemonLockPath), "sched.stop")
}

// RequestStop leaves a durable stop request addressed to ONE generation:
// the pid and boot token the record and ack describe. A scheduler only
// honours a request that names its own generation, so a stale ask can never
// stop a successor that inherited the state directory.
func RequestStop(pid int, token string) error {
	return os.WriteFile(StopRequestPath(), []byte(fmt.Sprintf("%d %s\n", pid, token)), 0600)
}

// ConsumeStopRequest reports whether a stop was requested for THIS
// generation (matching pid, and matching boot token when the requester knew
// one) and clears the file. A request addressed elsewhere is dropped
// unheard, so it can neither be applied to the wrong scheduler nor linger.
func ConsumeStopRequest(pid int, token string) bool {
	b, err := os.ReadFile(StopRequestPath())
	if err != nil {
		return false
	}
	f := strings.Fields(string(b))
	_ = os.Remove(StopRequestPath())
	if len(f) == 0 {
		return false
	}
	want, perr := strconv.Atoi(f[0])
	if perr != nil || want != pid {
		return false
	}
	if len(f) >= 2 && f[1] != "" && token != "" && f[1] != token {
		return false
	}
	return true
}

// ClearStopRequest drops any request left over from a previous generation,
// so a stale ask can never shut down a scheduler that was started later.
func ClearStopRequest() {
	_ = os.Remove(StopRequestPath())
}
