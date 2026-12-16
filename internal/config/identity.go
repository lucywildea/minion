package config

import (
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
// The three predicates every caller needs are deliberately separate:
//
//	member    — holds at least one of this state directory's files;
//	serving   — holds the lifetime lock, or (record-less legacy daemon)
//	            holds the database AND runs a serving subcommand;
//	signalable— serving, or procfs is unavailable and the recorded process
//	            is the one the record names.
//
// An unreadable descriptor table is absence of evidence, never evidence of
// absence: callers treat it as "not a member" only for actions whose own
// arbitration (the lifetime lock) can still refuse safely.

// resourceKind names one of the files a scheduler of this state directory
// necessarily opens.
type resourceKind int

const (
	// resourceLifetime is the daemon lifetime lock: held by exactly one
	// serving scheduler for its whole life.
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
// This is the fallback used when a resource cannot be stat'ed (an
// unreadable lock file), so a kernel descriptor path can still be matched
// exactly — after symlinks are resolved, a path comparison is exact, not a
// prefix test.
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
	fdDir := filepath.Join("/proc", strconv.Itoa(pid), "fd")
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

// servingCommand reports whether pid's command line names a scheduler
// subcommand. Only the first non-flag argument is a subcommand, and a bare
// `run` is the serving daemon while `run <file>` is a one-shot client.
// Corroborated by the database handle by the caller, so `rclone serve http`
// (a different program, different files) can never match.
func servingCommand(pid int) bool {
	raw, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "cmdline"))
	if err != nil || len(raw) == 0 {
		return false
	}
	args := strings.Split(strings.TrimRight(string(raw), "\x00"), "\x00")
	if len(args) < 2 {
		return false
	}
	verb := ""
	for _, a := range args[1:] {
		if strings.HasPrefix(a, "-") {
			continue
		}
		verb = a
		break
	}
	switch verb {
	case "run":
		// Bare `run` (no flags, no schedule) is the daemon child. A
		// launcher always carries `-d` or a schedule filename.
		return len(args) == 2
	case "daemon", "serve":
		return true
	}
	return false
}

// SignalAuthority is the answer to "may `down` signal this pid?".
type SignalAuthority int

const (
	// SignalRefused: readable evidence says pid holds none of this state
	// directory's scheduler resources. It must not be signalled and its
	// PID record must be preserved.
	SignalRefused SignalAuthority = iota
	// SignalAllowed: pid provably serves this state directory.
	SignalAllowed
	// SignalUnverified: the platform cannot show descriptor ownership
	// (no procfs). The caller may fall back to the recorded (pid, boot
	// time) pair, which is the strongest evidence available there.
	SignalUnverified
)

// SignalAuthorityFor decides whether a signal may be delivered to pid. The
// evidence is positive file ownership; an unrelated process that merely has
// a log file in the state tree (or a shared HOME) is refused, and so is a
// record copied from another installation.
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
	if kinds[resourceLifetime] {
		return SignalAllowed, ""
	}
	if kinds[resourceDatabase] && servingCommand(pid) {
		return SignalAllowed, ""
	}
	return SignalRefused, "it holds none of this state directory's scheduler resources"
}
