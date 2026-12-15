# 013. Competition Hosted Rooms: Fail-Closed Checks, Durable Settlement

## Status

Accepted (author decision, 2026-12-16).

## Context

cascade-backend v1.11 lets a service host reserve a competition room with a
frozen roster snapshot, and drives it with a room-operation pipeline
(`internal/hosted/manager.go::Reserve`,
`internal/hosted/operations.go::Submit`). avalon-plugin v1.4.0 added a fourth
event tier for that pipeline (`room.operation.check`) and a delivery event for
its end state (`match.settled`).

Three structural facts shaped every choice below:

- The reservation lives in the parent process, the engine in a disposable
  child process. `internal/hosted` must not import `internal/plugin`, so the
  pipeline reaches the plugin runtime through injected seams
  (`internal/hosted/manager.go::SetOperationHooks`, wired in
  `internal/app/cascade.go`).
- A required lineup check that cannot answer is not a check that passed.
  Everything else in the plugin stack is fail-open by design
  (`internal/plugin/hub.go::admitCore`, 0010) — that default would let an
  unverified tournament bracket kick off.
- `match.settled` is downstream scoring input, but the hosted child's working
  directory is deleted on teardown (`internal/hosted/local.go::launch`),
  so a WAL written there is worthless.

## Decision

### 1. Every uncertainty in the check pipeline is fail-closed and costs an engine call nothing

`internal/hosted/operations.go::runOperation` parks the receipt in `waiting`
and returns before touching the engine when:

- the seams are not wired, or the frozen `policyVersion` resolves to zero
  enabled checks (`internal/hosted/manager.go::policyChecks`) — "no checks
  configured" is deliberately not read as "no checks required";
- a `required` check produced `timeout`, `unavailable` or `stale`
  (`internal/data/bean/hosted_competition.go::OperationVerdictClass`);
- the shared decision deadline was exhausted before a required check got its
  turn (`internal/hosted/manager.go::checkBudget`);
- the engine handoff itself failed
  (`internal/hosted/operations.go::EngineStart`);
- the receipt could not be written to the ledger
  (`internal/hosted/operations.go::finish`) — a receipt we cannot durably read
  back is a receipt that must not claim `applied`.

`waiting` is the only status that carries no claim about the engine, so it is
the correct resting state for every "we do not know". The room stays
pre-match and the caller can retry with a fresh `operationId`.

The consult path was built as a separate transport
(`internal/plugin/competition.go::callCheck`) rather than a new case in the
veto pipeline precisely so it cannot inherit fail-open behaviour by accident.
`internal/plugin/competition.go::parseCheckVerdict` classifies a malformed
body, an unsigned reply, a non-2xx status and a deny without a readable reason
as `unavailable`; `internal/plugin/competition.go::classifyCheckVerdict` turns
a verdict whose `checkedGeneration` / `checkedRevision` do not match the
proposal into `stale`, which the pipeline treats as "no verdict". A plugin
that answers nonsense never grants a start.

### 2. matchId is allocated and persisted before the first consult

Binding failures (`generation` / `grantVersion` / `expectedRevision`) answer
409 with no receipt at all, but once the proposal is accepted the operation
allocates `m_<ULID>` and writes the `pending` receipt
(`internal/hosted/operations.go::persistReceipt`) before any consult. The
reason is the one window that cannot be made atomic: the engine call may
succeed while we lose the answer (crash, deadline, child exit). The receipt is
then the only arbiter, and it has to already carry the match identity so a
retry resolves to the same fixture instead of allocating a second one.

The contract agrees: its `waiting` fixture shows `matchId` while
`status=waiting`. The accepted cost is that `denied` receipts also carry a
matchId that will never be used.

### 3. Consultations are at-most-once, ordered, short-circuiting, and never queued

Each enabled check gets exactly one request per operation, in policy order;
the first explicit `deny` short-circuits the rest and the engine. Retrying is
the caller's job under a new `operationId`: the idempotency key is
(`generation`, `operationId`) with a normalized body digest
(`internal/hosted/operations.go::canonicalDigest`), so a byte-equivalent
replay returns the stored receipt and a differing replay is
`OPERATION_ID_CONFLICT`.

For the same reason the consult tier does not go through the outbox:
`internal/plugin/eventv2.go::tierFor` maps it to a synchronous call, not a
queued delivery (`game.over` remains the only other delivery event). A retried
or backlogged verdict would describe a room revision that is already stale.

### 4. Durability is injected at launch, not defaulted by the child

The parent owns the long-lived location:
`internal/hosted/manager.go::SetOutboxRoot` (wired to
`<basePath>/data/hosted-rooms/plugin-outbox`) allocates one directory per
room, carried in `internal/hosted/manager.go::LaunchSpec`, and
`internal/hosted/local.go::LocalLauncher` passes it as
`-Davalonhelper.pluginOutbox`. `internal/plugin/hub.go::resolveOutboxFile`
gives that override the highest precedence, above `CorePluginConfig.OutboxDir`
and the `<basePath>/data/plugins/outbox` default, so the same code runs
unchanged in a standalone server and in a hosted child.

Rejected: letting the child keep the WAL under its temp dir (deleted with the
room); a second outbox implementation for competition mode (two durability
paths drift). Parent-side ingestion of leftover child WALs was rejected here
too — and that rejection was wrong: the child is the only reader of its own
WAL, so a plugin that stayed offline for the match's whole life left a durable
record nobody would ever deliver, which is not what the contract's
"longer-lived manager service" clause means. It is built now; see 014.

### 5. Write-ahead before ack, and withdrawal when the write fails

`internal/plugin/competition.go::SettleHostedMatchFromGameOver` reports
success only after `internal/plugin/hub.go::enqueueDeliverSync` has the record
on disk, and only then flips the settled flag (`internal/plugin/competition.go::Settled`)
for good. When the persist fails, the queued record is withdrawn by
event id (`internal/plugin/outbox.go::filterDrop`) and the settle flag is
rolled back (`internal/plugin/competition.go::rollbackSettle`), so the next
attempt cannot ship two `eventId`s for one match. The failure is counted
internally (`internal/plugin/hub.go::FailedHandoff`), not in the plugin status
payload.

Known limit, accepted: the withdrawal is in-memory. If the disk rejects the
original write, nothing of that attempt is on it either; a failure that lands
*between* write and ack can replay one ghost record after a restart, which the
eventId dedupe contract already covers.

### 6. Which terminal facts emit match.settled

| Fact | outcome | terminalReason |
|---|---|---|
| Engine settlement received via `game.over` | `win` (winner refs) / `draw` (empty list) | `completed` |
| Room torn down while started and unsettled (close or lease loss) | `abandoned` | `room_closed` |
| Started match with no obtainable engine settlement | `unknown` | `engine_settlement_unavailable` |
| Room that never started | *no event* | — |

The teardown emission is a single hook point:
`internal/app/cascade.go::CloseServerHook` calls
`internal/plugin/default.go::AbandonHostedMatch` before the gateway and
manager stop, because after the child exits there is no state left to settle
from. A room that never started has no bound match identity, and inventing one
would hand downstream a fixture that no reservation ever agreed to. `forced_end`
is in the contract but has no runtime trigger yet; when one is added it belongs
in this table, not in the game-over listener.

### 7. Lock discipline for entry state

Competition state (`revision`, `joined`, `expiresAt`, receipts) is serialized
by `internal/hosted/manager.go::opMu` first and the manager map lock
second; the reverse order is forbidden. `internal/hosted/manager.go::withEntry`
is the only place that takes both, and helpers called from inside
`Reserve` — which holds the manager lock for its whole body — must not take it
again (`internal/hosted/manager.go::outboxDirFor` is intentionally lock-free).
This was not theoretical: the first version of `outboxDirFor` self-locked and
deadlocked `internal/hosted/operations_test.go::TestServiceReservationEcho`.

### 8. Scope cuts taken deliberately

Recorded so the next reader does not mistake them for oversights:

- **Only `start` is implemented.** Other operation types answer 400 with an
  explicit "not supported by this runtime yet"
  (`internal/hosted/operations.go::OperationTypeStart`); the pipeline shape
  (proposal → checks → transition → observation) does not need to change to
  add the rest.
- **`grantVersion` never advances.** `internal/hosted/manager.go::Renew`
  extends the lease only. The pipeline still validates the binding and answers
  `internal/hosted/competition.go::CodeGrantRevoked`, so revocation needs no
  pipeline change once a producer exists.
- **`joined` has two drivers only**: activation resolved against the frozen
  roster (`internal/hosted/manager.go::Activate`) and bot seats filled at
  start. There is no child→parent report channel, so a human joining the child
  room does not move the parent's roster; the field is an upper bound, not a
  live presence readout.
- **An unknown `policyVersion` is not rejected at create.** Roster shape is
  validated at reservation (`internal/hosted/competition.go::validateCompetition`),
  policy is resolved at operation time and resolves to zero checks, i.e.
  `waiting`. Creating a room must not fail because the operator has not wired
  the plugin runtime yet.
- **The contract markers stay where they are.** The published contract still
  carries `x-planned: true` on `/events/room.operation.check` and
  `/events/match.settled` ("until the Avalon runtime implements them", per its
  own description). The runtime now does, so the three-way drift script reports
  exactly those two events until the markers are dropped in the contract repo.
  Removing them is an API-owner change, not an Avalon-side one, so it is left
  as an open follow-up rather than done here; the Avalon-side check
  (`internal/plugin/eventcatalog_test.go::TestEventCatalogDocInSync`) is green.

## Consequences

- The hosted pipeline is testable without an engine or a plugin hub: the seams
  are five function values, and the tests assert call order (persist → consult
  → engine) as the proof of write-ahead.
- `waiting` is now load-bearing for operators, not an edge case: a plugin that
  is merely unreachable freezes competition rooms instead of silently waving
  them through. That is the intended trade, and the reason the receipt carries
  a human-readable `reason` naming the gap.
- The outbox root becomes part of the hosted deployment: if
  `data/hosted-rooms` is ephemeral, `match.settled` durability is a lie. It sits
  in the same directory as the receipt ledger for exactly that reason.

## Verification

- `internal/hosted/operations_test.go::TestOperationRequiredGapWaitsWithoutEngine`
  / `TestOperationSharedDeadlineExhaustedIsFailClosed` /
  `TestOperationConsultSeamMissingIsFailClosed` /
  `TestLedgerFailureBlocksEngine` — fail-closed with zero engine calls.
- `internal/hosted/operations_test.go::TestOperationIdempotentReplayAndConflict`
  / `TestOperationAppliedAllocatesMatchIdAndRevision` — replay, conflict,
  revision and matchId allocation.
- `internal/hosted/operations_test.go::TestLeaseRenewAndGrantBinding` /
  `TestLeaseLossClosesRoomAndFreesCapacity` — lease and grant semantics.
- `internal/hosted/operations_test.go::TestLaunchSpecCarriesPersistentOutbox` —
  the child receives a per-room directory outside the temp dir.
- `internal/plugin/competition_test.go::TestRoomOperationCheckFixtureBytes` /
  `TestMatchSettledWinFixtureBytes` / `TestMatchSettledUnknownFixtureBytes` /
  `TestClassifyCheckVerdictStale` — contract fixtures byte-for-byte and verdict
  classification.
- `internal/plugin/hosted_outbox_test.go::TestMatchSettledWALSurvivesRestart` /
  `TestMatchSettledWALFailureBlocksAck` / `TestResolveOutboxFilePrecedence` —
  write-ahead, withdrawal, and override precedence.
- `internal/net/gateway/hosted_operation_test.go::TestHostedOperationFailClosedReceipts` —
  HTTP shape of the fail-closed receipts (202 + `waiting`, room still at
  revision 0).
