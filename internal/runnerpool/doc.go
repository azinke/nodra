// Package runnerpool provides cross-process admission accounting for local
// runner pools. It does not impose operating-system resource limits.
//
// A lease reserves its resources until Release succeeds or an inactive lease is
// explicitly recovered. The caller must only call Release after confirming
// cleanup, and must verify that all external jobs have stopped before calling
// Recover. A process exit or Quarantine leaves the reservation in place.
// List's Active field describes the lease owner, not the state of external jobs.
// TryAcquire never waits for the transaction lock: lock contention and
// exhausted resources both return available=false without an error.
// List, Recover, and Release wait at most 30 seconds for the transaction
// lock, or less if their contexts expire; Release applies that bound to its
// per-lease wait as well. In-progress filesystem calls are not interruptible.
// Once a ledger replacement commits, cancellation cannot undo it. An
// acquisition error can leave an orphan record if publication was uncertain;
// inspect List before explicitly recovering such a record.
//
// Runner, pool, run, job, and exclusive-device identities are persisted and
// must not contain secrets. Identities are case-sensitive, valid UTF-8, at most
// 4096 bytes, nonempty, free of control characters and surrounding whitespace.
// Each lease may name at most 4096 distinct exclusive devices.
//
// Operations require a private, trusted state root on a local filesystem with
// reliable advisory file locks, atomic rename, and file and directory fsync.
// Filesystem access controls must be bounded by Linux POSIX permission bits.
// Ancestors must not be symlinks, must be owned by the current user or root,
// and must not be writable by others unless sticky. The package does not
// protect against the same user or an administrator modifying/removing state,
// filesystem failures that falsely report successful sync, or unsupported
// network filesystem locking semantics. Lock files are never unlinked and
// staging files left by interrupted or failed writes are not garbage-collected
// automatically; these consume filesystem entries over time.
//
// The durable filesystem implementation is currently available only on Linux.
// Other platforms return an explicit unsupported error rather than assuming
// their ACL and filesystem durability semantics are safe.
package runnerpool
