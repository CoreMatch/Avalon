# 014. Hosted WAL Replay Lives in the Manager Hub

## Status

Accepted (author decision, 2026-12-16). Reverses the rejection recorded in
0013 §4 ("parent-side ingestion of leftover child WALs — not built").

## Context

avalon-plugin v1.4.0 puts the managed-room queue on the manager side, not in
the room: "The managed-room queue lives in the longer-lived Avalon manager
service outside the temporary per-room data directory, so retained records
survive room reclamation and a delivery-worker restart", and `match.settled`
has to reach subscribers "including matches whose room closes while a recipient
is offline".

0013 §4 delivered half of that. It made the child's WAL survive the room by
pointing the child at a persistent sibling directory, and explicitly rejected
parent-side ingestion. That rejection left a hole nobody closes: the child
process is the only reader of its own WAL, and it dies when the room is
reclaimed. A plugin that stays unreachable for the lifetime of the match —
exactly the case the contract names — therefore strands its record forever in
a directory no process will open again. "Durable and unread" is not delivery.

Two further constraints picked the shape:

- The child cannot hand over synchronously at settle time. There is no
  child→parent report channel at all (0013 §8 records this for `joined`), and
  inventing one for a single event would put a second durability path in the
  runtime — the thing 0013 §4 rejected twice over.
- The parent must not grow a second delivery loop. `internal/plugin/hub.go`
  already owns backoff, expiry, capacity eviction and the counters; a parallel
  replay path would drift from them immediately.

## Decision

### 1. Import the leftover WAL into the parent's own queue, then delete the source

`internal/plugin/reclaim.go::ReclaimHostedOutbox` takes one room directory and
`internal/plugin/reclaim.go::ReclaimHostedOutboxes` sweeps the whole root. Both
end in `internal/plugin/reclaim.go::reclaimOutbox`, which parses each JSONL
line and re-queues it into the owning plugin's `internal/plugin/outbox.go` with
`Persist=true` — i.e. the record now lives in the parent's long-lived WAL and
is delivered by the ordinary worker. Nothing new delivers anything.

`eventId` and `enqueuedAtMs` are carried verbatim, so plugin-side dedupe,
retry/backoff progression, `maxEventAgeHours` expiry and `outboxCapacity`
eviction all keep their meaning across the handoff. A record imported near the
end of its life is dropped for being old rather than resurrected.

### 2. Ownership is decided by file name, and an ownerless file is kept

`internal/plugin/reclaim.go::pluginForOutboxFile` maps
`outboxFileName(pluginName) + ".jsonl"` back to the plugin, skipping disabled
entries. A WAL nobody owns (plugin removed from `Plugins.json`, or disabled)
stays on disk with a warning: configuration drift is an operator problem, and
silently deleting the only copy of an undelivered settlement is the runtime
taking the blame for it.

### 3. The handoff is all-or-nothing, with the parent write as the commit point

`internal/plugin/reclaim.go::reclaimWAL` imports into memory, calls
`internal/plugin/outbox.go::flush`, and deletes the source file only when that
write succeeded. On failure it withdraws exactly the imported ids
(`internal/plugin/outbox.go::filterDrop`, seeded from
`internal/plugin/outbox.go::queuedIDs` for the skip-what-is-already-queued
rule) and counts `failedHandoff`.

The reason for all-or-nothing instead of "import and start delivering": the
source file is still the only durable copy. If the parent delivered from an
unpersisted import and then failed to delete the source, the next sweep would
re-deliver the same `eventId` after a successful ack — a duplicate the contract
tolerates but this handoff can cheaply avoid. The one window that cannot be
closed is "parent delivered, crashed before deleting the source", covered by
the plugin-side `eventId` dedupe the contract already requires.

### 4. Two triggers, no polling

- Room teardown: `internal/hosted/manager.go::reclaimOutbox` runs from
  `internal/hosted/manager.go::run` after the launch call has returned, which
  is the deterministic proof the child is gone. It runs with the manager lock
  released (the entry transition is a closure, replay is file IO) and only
  when the room actually had a persistent directory.
- Parent start: `internal/app/cascade.go::wireHostedOutbox` sweeps the root of
  rooms that never got handed off (previous run died mid-teardown, or the hook
  was not wired yet).

`internal/hosted/manager.go::SetOutboxReclaim` is the seam. `internal/hosted`
still does not import `internal/plugin` (0013 Context), and with the seam
absent — or with no plugin runtime yet — the records simply stay where they
are, which is durable, and the next parent start picks them up.

### 5. Reused delivery means the queue must be kicked

The deliver worker sleeps for its backoff between attempts
(`internal/plugin/hub.go::run`). An imported record is brand new work, so
`reclaimWAL` calls `internal/plugin/hub.go::wake` after the flush; without it
a settlement that was waiting on a room that no longer exists waits again for
a timer nobody reset.

## Rejected alternatives

- **Synchronous child→parent handoff at settle time** (the option (b) of the
  gap report): needs a new cross-process channel and a second durability path
  for one event.
- **A parent-side ticker guessing which child WALs are abandoned** (mtime /
  age heuristics): guesses where `run()` already knows, and would read the WAL
  of a live child that is still retrying on its own.
- **Replaying straight from the child file in the parent worker** without
  importing: two read paths over two WAL formats, and the parent's queue depth,
  capacity and status counters stop describing what is actually pending.

## Consequences

- `data/hosted-rooms/plugin-outbox/<roomId>/` is a handoff directory, not a
  resting place: after a successful import it is empty and removed. A
  persistent non-empty directory now means something specific (no runtime
  wired, or no owner plugin) and both cases log a line naming the file.
- The manager's outbox capacity is now shared with imported hosted records, so
  a long plugin outage plus many closed rooms can evict older records. That is
  the same bounded-retention behaviour as any other backlog; it is reported as
  `evicted`/`dropped`, not hidden.
- Hosted settlement durability no longer depends on the child's own process
  lifetime, which is what the contract's "longer-lived manager service"
  sentence asks for.

## Verification

- `internal/plugin/hosted_reclaim_test.go::TestReclaimHostedOutboxDeliversAfterRoomIsGone`
  — offline plugin → settle → child exit → new (manager) hub instance →
  delivered once with the original `eventId`, room directory gone.
- `internal/plugin/hosted_reclaim_test.go::TestReclaimHostedOutboxKeepsSourceWhenParentWALUnwritable`
  — parent write blocked → nothing imported, source kept, no delivery, one
  `failed_handoff`; unblocked → same `eventId` delivered exactly once.
- `internal/plugin/hosted_reclaim_test.go::TestReclaimHostedOutboxesSkipsForeignAndPrunesEmptyDirs`
  — ownerless WAL and empty directories are left/pruned as specified.
- `internal/hosted/reclaim_test.go::TestOutboxReclaimHandsOffAfterChildExit` /
  `TestOutboxReclaimIsOptional` — hook fires once per room, after the child
  wrote its WAL, outside the manager lock, and stays silent when the room has
  no persistent directory.
- `internal/app/hosted_outbox_wiring_test.go::TestWireHostedOutboxReclaimsOnStartAndOnRoomExit` /
  `TestWireHostedOutboxWithoutRuntime` — the startup seam sweeps a previous
  run's leftovers, and with no plugin runtime wired the records stay on disk.
