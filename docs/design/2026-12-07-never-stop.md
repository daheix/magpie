# Never-stop routing groups (design)

Status: implemented on `origin/main` `2293e8cc` (magpie 0.1.5905 line) as the
built-in plugin `plugins/neverstop` plus ~180 lines in the serve loop.
Opt-in per group. Default behaviour is byte-identical to upstream.

## Problem

magpie's default loop is tuned for "fail fast, spend little": a request
walks a group's members once, retries the last one a bounded number of
times (`lastRetries=2`, `rateRetries=3`, pauses 1s→8s), waits a bounded
`groupBudget=540s`, and if every member has failed it returns the error
to the client. Combined with `patience` replan rounds (≤12) that is the
right default for a chat turn — and the wrong behaviour for the users who
run 7×24 agent workloads on routing groups (a long task, a coding agent,
an unattended pipeline). Observed on a live gateway (2026-12-07,
455 routes): one request took 512s and still ended 422 after 5 tries;
another asked 52 members because the group had 41 nested members; a
single-member group whose only member starts slowly paid 2×120s on every
request. Three default rules cause it:

1. **Give-up points stack.** `passing()` bounds same-candidate retries,
   `patience` bounds member rounds, `groupBudget` bounds the walk. When
   the last of the three expires, the loop ends the request.
2. **Rest is key/account-granular.** `restAfterMarked` writes a rest on
   `restKey()` (provider@user, or the key id) — not on the model. One
   member's transient failure (an NIM queue 503, a content-safety 422 on
   one model) benches every other model behind the same key for 60s.
3. **Permanent-free models are treated as accounts.** A 429 from a
   forever-free tier (NVIDIA NIM free, kado) rests the key for a minute,
   when the right behaviour is "rotate to the tail and ask the next".

Also missing: a model's own pace is not used to size its retry waits, and
an exhausted allowance has no "wait for the renewal" state with a
background probe — the group either hammers a used-up account or the
operator watches it.

## Design

### Two classes of model, one loop

| Class | Mark | Failure behaviour |
|---|---|---|
| Permanent-free (NVIDIA NIM free tier, kado, …) | `provider.AlwaysFree` (user-marked: `magpie provider set <id> alwaysfree=on`) or the plugin's detector mark | Any failure → rotate to the tail of the queue, ask the next; never held, never rested for a 429 |
| Credited (plan / allowance / prepaid) | default | In-allowance failure → retry the same candidate after an adaptive wait; a second failure inside the 60s window → rotate to the tail; allowance exhausted → hold until the vendor's renewal word (Retry-After / "resets at …"), else next 09:00 local, else +24h; a background probe asks every hour and lifts the hold when it answers |

The loop's only exit is the client going away. No branch ends the request
on a failure while any member remains in play; a hold has a renewal time,
not an end.

### Adaptive backoff — three gears from the model's own pace

`internal/gateway/loopolicy.go` keeps a per-seat pace sample (last 32
first-token times). The retry wait is the gear its pace argues for —
30s / 60s / 90s (`BackoffFor`) — and the slowest wait ever observed
argues for half of itself, capped at 90s (`BackoffFromMax`, the
"反向同步" of the observed maximum). A vendor's `Retry-After` wins over
the gear, capped at 2× the ceiling. Recent first-token samples are
p90-ed, so one cold start doesn't move the gear.

### The serve loop: an outer re-walk (`neverWalk`)

The core wiring is deliberately small and lives in the same
`serve()` walk, not in a middleware and not in a second router:

```
        ┌────────────────────────────────────────────────┐
        │ neverWalk: for i := range cands                │
        │   held?          → skip (no write)             │
        │   paced?         → sleep the member's pace     │
        │   failed try?    → neverDecide:                │
        │                     retry-same | rotate-tail   │
        │                     | hold (skip until due)    │
        │   all held / all failed                        │
        │        ↓                                       │
        │ neverGone:                                     │
        │   never && held error && client still there?   │
        │     reset neverWriter, wait neverRestartWait,  │
        │     restore queue + budgets, goto neverWalk    │
        │   client gone? → return (only exit)            │
        └────────────────────────────────────────────────┘
```

- `neverWriter` (114 lines, `loopolicy_wire.go`) wraps the real
  `http.ResponseWriter` for a never-stop walk. It holds back any
  `≥400` status and its body — so an inner `failTo`/`503` branch that
  upstream would have written becomes a round of the loop. A reply that
  starts (`<400`, headers, stream) passes straight through, because once
  the agent has words a later failure is the reply's stream error, not a
  status another try can take back. `Flush`/`Hijack`/`Push` pass through
  only when no error is held; a held error reports `ErrNotSupported` and
  is never written to the agent.
- The restart condition is exactly: `never && neverW != nil &&
  r.Context().Err() == nil && call.Status >= 400 && !kept.sent`. Before
  restarting, `Retry-After` / `X-Should-Retry` are deleted from the
  header map (they were the walk's own, not the client's), the writer is
  reset, and the queue is restored.
- Restored on restart: `cands`, `strictLeft`, `briefLeft` (a walk may
  extend them), `skipped`, the replan counters (`again`, `refusals`,
  `planAgain`, `repicked`), the pacing state (`busyNow`, `rounds`,
  `waitFrom`), `keptAsked`/`cuts`, `lastCutDone`/`freshNext`, the
  room/plain/void trackers, the allowance maps (`overAsked`,
  `creditsAsked`, `emptied`), `regionAsked`/`unreachedAsked`/
  `unservedBy`, `gaveWay`, `other`/`resort`/`forbade`, and
  `call.Status`/`call.Error`/`call.Usage.ErrType`. Without this the
  second walk would be cut short by state the first walk accumulated.
  `resealed`/`floored`/`reloops` are deliberately kept: they are
  per-request safety latches, not per-walk budgets.
- `neverRestartWait`: if any member is held for its allowance, wait
  until the earliest hold is due, clamped to `[1s, 90s]`; otherwise the
  gear for the queue's first member (`max(BackoffFor, BackoffFromMax)`);
  no policy / empty queue → `BackoffFast` (30s).
- Per-member pace: a member rotated to the tail waits its own pace
  (`neverNext[seat]`) before its next turn. A queue of members that all
  fail fast therefore can't hammer a vendor; the sleep is on
  `r.Context()` so a disconnected agent ends it at once.
- The single-member `ActHold` branch still `goto neverGone`; because
  the error is held by `neverWriter`, nothing is written and the outer
  loop takes over. The agent sees a waiting request, not a 503.

### The policy (`loopolicy.go`, pure)

`Decide(FailInput) Decision` — the whole decision table:

| Kind | Free | Window fails | Action |
|---|---|---|---|
| any | yes | any | `ActRotateTail`, no wait (pace instead) |
| `FailAuth` | no | any | `ActHold` until `ResetAt`/`NextReset` (24h or next 09:00) |
| `FailQuota` / `FailCredit` | no | any | `ActHold` until vendor reset, else next 09:00, else +24h |
| `FailPermanent` | no | any | `ActRotateTail` (waiting won't change the answer) |
| `FailOther` | no | < 2 | `ActRetrySame`, wait = gear |
| `FailOther` | no | ≥ 2 | `ActRotateTail`, wait = gear |

`FailWindow` counts consecutive failures per seat, reset on an answer or
on rotation. `NextResetAt` is next 09:00 local when the vendor names
nothing (allowances renew daily); `neverResetAt` prefers `Retry-After`
then the body's `resets_in_seconds`.

Installation is through `InstallLoopPolicy` / `LoopPolicyFor`;
`NeverRunning(LoopGroup{ID, NeverStop})` is the loop's first question and
a nil policy means "upstream rules" — so the default path never touches
this code.

### The plugin (`plugins/neverstop`)

- Registered in `plugins/all`, `pluginrt.Register(Manifest{ID:
  "neverstop", Apply})`; built into the binary like every upstream
  plugin (no runtime loading — the official pattern).
- `Apply` installs the `LoopPolicy` for groups with `NeverStop` (or every
  group with `AllGroups`), wires `Held`/`Free`/`Stats`/`NoteFailure`/
  `NoteSuccess`/`Hold` to the in-memory `state`, starts the background
  `probeLoop`, and withdraws the policy on dispose.
- `inUse()` counts `NeverStop` groups so the plugin runtime can report
  "in use" but still lets the user switch it off.
- State in `~/.config/magpie/neverstop-state.json` (atomic rename, 0600):
  holds, the permanent-free detector, pace samples. Load drops expired
  holds; a corrupt file starts fresh; a save that can't write is quiet.
- Background loop (hourly by `CreditProbeHours`, saves every 10 min):
  - `probeHeld`: one silent minimal `/v1/chat/completions` per held seat;
    a 200 — or a 429 for a permanent-free model — lifts the hold.
  - `detectFree`: a provider whose runs stayed clean `FreeDetectDays`
    and was asked ≥3 times is marked permanent-free (that is exactly the
    class that "serves forever"); `AlwaysFree` providers are marked
    without the plugin's own state.
- Settings: `AllGroups`, `CreditProbeHours` (1/2/6/12/24),
  `FreeDetectDays` (0/3/7/14/30; 0 disables).

### Config surface

```jsonc
// providers.json
{ "id": "nvidia", "alwaysFree": true }        // or: magpie provider set nvidia alwaysfree=on
// groups
{ "id": "never-stuck", "neverStop": true }     // or: magpie group set never-stuck neverstop=on
```

Off by default: with the plugin off, or without `neverStop`, magpie's own
rules run unchanged (all `never*` helpers short-circuit on a nil policy).

## Test matrix

Everything in the new code is exercised; `go tool cover` reports 100.0%
of statements for both files.

### `internal/gateway/loopolicy_test.go` (policy core, 95 cases)

- `TestBackoffFor`: 30/60/90 gear boundaries at p90 first-token times,
  empty/degenerate samples.
- `TestBackoffFromMax`: reverse-sync (half of the max seen) and the 90s
  cap.
- `TestDecideTable`: every kind × free × window-fail combination, the
  Retry-After cap, the 24h / next-09:00 fallbacks.
- `TestNextResetAt`: before/after 09:00, weekend, timezone.
- `TestFailWindow`: note/count/reset, nil window no-ops.
- `TestModelStatsNote`: 32-sample ring, p90 indexing (ceil 0.9n).
- `TestLoopPolicyInstall`: install/replace/withdraw, `NeverRunning`.

### `internal/gateway/loopolicy_wire_test.go`

- `TestNeverStopRetriesUntilTheAgentGoesAway`: a group that always fails
  never answers a status; only cancellation ends it.
- `TestNeverStopWaitsOutAHoldAndWalksAgain`: all-held → wait → recovered
  member answers.
- `TestNeverStopPacesARotatedMember`: rotated member is not asked again
  before its 200ms pace (measured on the upstream's clock).
- `TestNeverStopPacedWaitEndsWithTheAgent`: a 1h pace sleep returns in
  <2s on cancel, with nothing written.
- `TestNeverWriterHoldsAnErrorOnly`: ≥400 held with body; <400 and
  started replies pass through; flush/hijack/push only when not held.
- `TestNeverWriterWithoutExtras`: a writer with none of the optional
  interfaces reports `ErrNotSupported`.
- `TestNeverRestartWait` / `...Clamps`: earliest hold wins; 1s floor /
  90s ceiling; no hold falls back to the gear; empty queue → `BackoffFast`.
- `TestNeverKind`: quota/credit/verify/restricted/prompt/protection/
  shape/image-size/transient classes, each through `failure()` first.
- `TestNeverResetAt`: Retry-After, body `resets_in_seconds`, neither.
- `TestNeverHeld`: no policy / policy without Held / a standing hold.
- `TestNeverDecide`: no policy / bare policy / full policy — asserts the
  whole `FailInput` (seat, kind, free mark, window count, Retry-After,
  reset, stats, next reset) and `NoteFailure`; second failure counted.

### `plugins/neverstop` (16 tests, 100.0% statements)

`TestSettingsRead`, `TestSeatParsing`, `TestApplyInstallsThePolicy`
(+ live closures: a quota decision holds and persists, a transient one
doesn't, `Hold`/`Stats`/`Free` read the same state),
`TestFreeMarks`, `TestProbeSeat` (200/500/429, free 429, unknown
provider, subscription seat, unbuildable URL), `TestProbeHeldLiftsOnAnswer`,
`TestDetectFree` (0 days, clean ≥7 days, AlwaysFree, recent, unasked,
already marked), `TestProbeLoopTicksAndStops`, `TestInUseCounts...`,
`TestStateLoadDropsDueHoldsAndSaveFailure`, state round-trip.

### CLI

`internal/cli/neverstop_cli_test.go`: `provider set <id> alwaysfree=on|off`
round-trips the field and prints it; `group set <id> neverstop=on|off`
likewise; unknown values error. `go vet` clean; `go build -tags nogui
./...` clean.

## Alternatives considered

- **Patch the constants** (`lastRetries=999999`…): rejects the client's
  own timeouts and hammers vendors without a model's-pace wait; no
  permanent-free/allowance distinction; no probe. Rejected.
- **A middleware that retries the whole request**: re-sends the whole
  body per member, double-bills, and cannot rotate inside one request's
  walk. Rejected.
- **A sidecar proxy wrapping magpie**: duplicates routing, loses
  affinity/rules/usage. Rejected.
- **Return 503 + Retry-After from the walk (first iteration)**: clients
  that don't retry drop the request, and a 7×24 task has no supervisor
  to. Replaced by the held-error outer re-walk.

## Rollout & rollback

- New behaviour is opt-in per group (or per plugin setting); defaults are
  byte-identical to today.
- Rollback: turn the plugin off, or drop `neverStop` on the group; no
  persisted state is needed for the default path.
- The plugin can only be compiled in (official plugin mechanism); until
  upstream merges it, the production binary stays official v0.1.5905 and
  never-stop runs only in a build from source with this branch.
