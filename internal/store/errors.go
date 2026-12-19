package store

import (
	"errors"

	"modernc.org/sqlite"
)

// IsTransient reports whether err is SQLite's own "come back later" answer:
// SQLITE_BUSY (primary code 5) or SQLITE_LOCKED (6). Extended result codes
// carry the primary code in their low byte, so a BUSY_SNAPSHOT or a
// LOCKED_SHAREDCACHE is still transient.
//
// Everything else is deterministic and must not be retried or treated as
// contention: in particular SQLITE_CONSTRAINT (19), which a trigger raises
// with an arbitrary message — a policy refusal whose text happens to say
// "database is locked" is still a refusal.
func IsTransient(err error) bool {
	if err == nil {
		return false
	}
	var se *sqlite.Error
	if errors.As(err, &se) {
		switch se.Code() & 0xff {
		case 5, 6:
			return true
		}
		return false
	}
	return false
}
