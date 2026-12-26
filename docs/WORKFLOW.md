# Orcha 2.0 Task Workflow

> Implementation contract for the Orcha 2.0 lifecycle on top of **bdd**
> (`github.com/apogeedev/bdd`). bdd is the durable source of truth; Orcha derives
> all transient runtime state from it. This document intentionally describes
> only the 2.0 design — the 1.x tracker and its mechanisms are listed once, in
> Section 12, as things to delete.
>
> Every bdd operation this document relies on exists today in the bdd Go API
> or CLI; Section 14 maps each one to its verified surface. Orcha 2.0 requires
> no bdd additions.

## 1. Design principles

1. **bdd owns durable work state.** Card status, assignee, worktree, labels,
   notes, parent edges, and audit events live in `.bdd/bdd.sqlite`.
2. **Orcha owns processes, not a second state machine.** Tmux windows and
   in-memory queues are disposable projections of bdd state.
3. **Reconcile instead of mirror.** One periodic loop reads bdd and drives each
   card toward its required runtime state. There is no watcher-plus-resync pair.
4. **Prefer derivation over sentinel labels.** Git answers whether a commit was
   merged; bdd status and the review verdict answer what should happen next.
5. **The daemon owns claims and review cards.** Agents do not race to claim
   work or create/reopen review cards.
6. **A worktree is durable resumable state.** Its path is stored in the bdd
   card's `worktree` field. Agent windows may be killed and recreated without
   losing work.
7. **Recovery never edits SQLite directly.** Every lifecycle mutation goes
   through bdd's public Go API, which already covers the full recovery surface
   (including `ReleaseCard`).
8. **The daemon uses the bdd Go API exclusively; agents use the bdd CLI
   exclusively.** Including the Director: it wires prerequisites atomically
   with `bdd create --parent <id>`.
9. **Single host.** One daemon, one workspace, one primary checkout. There is
   no multi-host coordination and no migration/compatibility layer (cutover
   from 1.x is performed by the external `bdd-migration` tool).

## 2. Actors and card kinds

### Actors

- **Director** — turns user intent into well-scoped bdd cards and blocking
  parent edges, using the bdd CLI directly. It does not implement work.
- **Implementer** — a `programmer`, `it`, or `qa` agent working on an
  implementation card.
- **Reviewer** — a `programmer` or `qa` agent working on a review card.
- **Daemon** — claims cards, manages worktrees and windows, creates/reopens
  review cards, consumes verdicts, merges branches, closes cards, and
  reconciles after failures. The daemon is the only actor that calls the bdd
  Go API.

### Card kinds

- **Implementation card** — a normal bdd `feature`, `task`, `bug`, or `chore`
  that produces a branch to merge.
- **Review card** — a bdd `task` created by the daemon with the label
  `review-of:<implementation-id>`.

There is exactly one review card per implementation card. The daemon enforces
that invariant and reuses the closed card on later rounds. Review linkage is
the `review-of:<id>` label — never parsed from title prose — and review cards
are never themselves reviewed.

A review card must **not** have its implementation card as a bdd parent.
Parent edges gate readiness on the parent reaching a done-category status, and
the implementation is still `awaiting_review` when its review must dispatch.
The label is the only linkage.

### Roles and conventions are runes

Standing instructions live in bdd runes, not cards and not repo markdown:

- `role/<name>` — one rune per role (`role/programmer`, `role/it`, `role/qa`,
  `role/director`).
- `conventions/main` — shared team conventions.

Agents load them at session start with `bdd rune get role/<name>` and
`bdd rune get conventions/main` (or via `bdd prime`, which summarizes or
inlines runes according to their prime designation). Runes have no status,
readiness, or claim — the card lifecycle below never applies to them.

## 3. Durable vocabulary

### Statuses

Orcha uses bdd's built-in statuses and their fixed categories:

| bdd status | Category | Meaning in Orcha |
|---|---|---|
| `open` | active | Unclaimed; dispatchable once bdd-ready |
| `in_progress` | wip | Claimed; a worker should be running or recoverable |
| `awaiting_review` | wip | Implementation committed; waiting on review or merge |
| `blocked` | frozen | Held outside the automated loop (human-managed) |
| `deferred` | frozen | Parked outside the automated loop (human-managed) |
| `closed` | done | Finished; branch merged for implementation cards |

**Readiness is bdd's predicate, not Orcha's.** `ReadyCards` / `bdd ready`
returns exactly the cards that are active-category, unassigned, without the
`human` label, and whose parents are all done-category. Orcha never
re-implements this filter. Because `awaiting_review` is wip-category, a
submitted card can never leak back into the ready queue, and because bdd
itself excludes `human`-labeled cards, escalation is enforced at the source.

### Labels

bdd labels are free-form strings; this is the complete vocabulary Orcha 2.0
attaches meaning to:

| Label | Meaning | Set by |
|---|---|---|
| `role:<name>` | Selects the agent role for the card | Director (classifier fallback for unlabeled cards) |
| `agent:<name>` | Optional override for which configured agent runs the card | Human or agent acting on explicit instruction |
| `runtime:<family>` | Latest launch's family: `claude`, `codex` or `opencode` | Daemon |
| `model:<name>` / `effort:<level>` | Latest launch's configured model and effort, when set | Daemon |
| `fallback-agent:<name>` | Latest launch used this fallback agent | Daemon |
| `launched-agent:<name>` | Exact configured agent of the latest launch | Daemon |
| `launched-fallback-for:<name>` | Agent replaced by the latest fallback launch | Daemon |
| `review-of:<id>` | Stable link from review card to implementation | Daemon |
| `review-approved` | Current review verdict | Reviewer |
| `review-changes-needed` | Current review verdict | Reviewer |
| `human` | Stop automation pending a human decision | Daemon (`HumanCard`), human, or implementer parking as a last resort |
| `orcha-selftest` | Bypass review for an Orcha dogfood task | Test harness |
| `override-max-rounds:<N>` | Per-card review-round cap, replacing the default for this implementation card only | Human |

Card titles and descriptions are plain prose. The classifier supplies and
persists only `role:` when that label is missing.

The table above is the **complete** label vocabulary: every 1.x mirror,
round-counter, and merge-sentinel label is removed, along with title-tag
parsing. The explicit list of removed labels and mechanisms lives in the
removed-mechanisms table (Section 12); none of it exists in 2.0.

## 4. Implementation-card lifecycle

```text
                         changes needed / merge repair
                    ┌──────────────────────────────────┐
                    ▼                                  │
open ── daemon claim ──► in_progress ── submit ──► awaiting_review
                                                       │
                                                       ├── approved or selftest
                                                       ▼
                                                   finalize ──► closed
```

| From | To | Actor | Durable action |
|---|---|---|---|
| none | `open` | Director | `bdd create` with all known blocking parents (`--parent`, atomic) and `role:` and optional `agent:` |
| `open` | `in_progress` | Daemon | `ClaimCard(id, agent)` (atomic; fails `ErrClaimed` if raced), then persist the worktree path via `UpdateCard{Worktree}`, create/reuse the worktree, spawn |
| `in_progress` | `awaiting_review` | Implementer | After verifying and committing: `bdd update <id> --status awaiting_review` |
| `awaiting_review` | `in_progress` | Daemon | Changes-needed verdict consumed: `UpdateCard{Status: in_progress}` (wip→wip; assignee and worktree retained), then spawn a fresh implementer in the stored worktree |
| `awaiting_review` | `in_progress` | Daemon | Fast-forward failed: same mechanism, with a rebase-on-local-`main` prompt |
| `awaiting_review` | `closed` | Daemon | Approval/self-test accepted and branch head is in `main`: `CloseCard` |
| any non-closed | same status + `human` | Daemon | `HumanCard(id, reason)` — atomic label + note; automation stops |
| `in_progress` implementation | `in_progress` + `human` | Implementer | Commit work in progress, then `bdd human <id> "<question, what was tried, options, recommendation>"` as the last note |
| `in_progress` + `human` | `in_progress` | Human or answered implementer | `bdd update <id> --remove-label human` after the human decision |

Mechanism notes:

- The back-into-work transition is **not** a claim. `ClaimCard` only accepts
  active-category unassigned cards; a resumed implementation is wip-category
  with its assignee intact, so the daemon moves it with a plain status update.
  The implementation never returns to `open` between review rounds — this
  avoids open-but-assigned ghost cards and removes any back-from-review ready
  path.
- When an implementation enters `awaiting_review`, its implementer window is
  killed and its concurrency slot is released. The worktree, branch, assignee,
  and bdd status remain. A later changes-needed verdict starts a fresh window
  in that worktree; preserving the old process for conversation context is not
  part of the workflow.

A human can resume a parked card in either of two ways:

- Answer in the worker window. The implementer removes `human` before continuing.
- Run `bdd note <id> "<decision>"`, then `bdd update <id> --remove-label human`.

### Self-test

An implementation labeled `orcha-selftest` follows the same submission step:
the agent sets `awaiting_review`. The daemon treats that state as approved and
finalizes without creating a review card. Submission needs only the status
update.

## 5. Review-card lifecycle

```text
closed ── clear old verdict, then ReopenCard ──► open ── daemon claim ──► in_progress
  ▲                                                                          │
  └──────────────── daemon consumes verdict and closes ──────────────────────┘
```

On implementation submission the daemon queries cards labeled
`review-of:<implementation-id>` (including done-category), then:

| Observation | Daemon action |
|---|---|
| No review card | `CreateCard`: type `task`, high priority, labels `review-of:<id>`, `role:<reviewer-role>`; plain prose title |
| One closed card with `review-approved` | Preserve the verdict; proceed to finalization (merge-repair path) |
| One closed card with `review-changes-needed` | `RemoveLabel` while still closed, then `ReopenCard` |
| One closed card with no verdict | `ReopenCard` (daemon crashed between clear and reopen) |
| One open/in-progress card | Dispatch or keep monitoring |
| More than one card | `HumanCard` on the implementation; never guess which duplicate is canonical |

Then, for an open review card: the daemon claims it with
`ClaimCard(review, reviewer)` and spawns the configured reviewer. The reviewer
appends feedback as notes and applies exactly one verdict label — no other
lifecycle mutation. The daemon reads the verdict, closes the review card, and
advances the implementation per Section 4.

Clearing the old verdict **before** reopening is deliberate. A crash between
the two operations leaves a closed review with no current verdict, which
reconciles safely (row above). Reopening first could briefly expose a ready
card carrying a stale verdict. (`ReopenCard` also clears the previous
reviewer's assignee, so each round is a fresh claim.)

The reviewer's role comes from the review card's `role:` label, set by the
daemon from configuration when it creates the card. On each round the review
card's own `agent:` wins, otherwise the daemon uses the reviewer configured
for the agent that did the implementation work.

### Review rounds

The round number is derived, not stored:

```text
1 + count(update events on the review card whose payload adds review-changes-needed)
```

bdd records every label change in the card's append-only audit events
(`bdd history` / `Events`), so no round-counter label exists. Because the
daemon clears the verdict before each reopen and the reviewer applies exactly
one verdict per round, each round contributes exactly one such event. The cap
is **10 rounds** (`DefaultMaxReviewRounds`), unless the implementation card
carries an `override-max-rounds:<N>` label, in which case `N` is the cap for
that card instead — higher or lower than the default. A malformed value
(non-numeric, zero, or negative) is ignored: the configured default applies
and the daemon logs a warning. If a changes-needed verdict would make the
next round exceed the effective cap, the daemon calls `HumanCard` on the
implementation with a note naming that cap and does not resume it.

**Recovering an escalated card.** An implementation stuck at the cap stays in
`awaiting_review` with the `human` label and its review card holding an
unconsumed `review-changes-needed` verdict. To grant it more rounds and
resume automation:

```text
bdd update <impl-id> --add-label override-max-rounds:20 --remove-label human
```

Both the label and the removal are required in the same command: raising the
cap alone leaves the card parked (still `human`-labeled, so `bdd ready`
excludes it), and removing `human` alone just re-escalates it on the next
reconcile tick. Applying both lets the next tick resume the implementer in
its existing worktree.

## 6. Reconciliation loop and concurrency

Orcha runs one periodic reconciliation loop. Each iteration:

1. Reads bdd-ready cards (`ReadyCards`).
2. Reads `in_progress` and `awaiting_review` cards.
3. Reads closed cards that still have a non-empty `worktree` field.
4. Inspects deterministic tmux window names and stored worktree paths.
5. Performs idempotent actions from the recovery table in Section 8.
6. Fills free concurrency slots in dispatch-priority order.

The loop is both normal dispatch and recovery; there is no event watcher and
no separate resync path. The loop is purely poll-based: bdd hooks fire only on
CLI mutations, not on the Go API the daemon uses, so hooks cannot carry the
lifecycle. At most they are a future latency optimization for agent-side CLI
mutations, and they are out of scope for 2.0.

`dispatch.max-active` counts live and starting workers using slots. An implementation in
`awaiting_review` has no implementer window and consumes no slot. Reviewers
and implementers share the same cap. Parked workers keep their window, session,
worktree and claim while using no slot once bootstrap has settled. Unparking
can temporarily exceed the cap. New dispatch waits for a free slot and
existing workers keep running.

Queue order:

1. implementation resumes after changes-needed or merge repair;
2. review cards;
3. P0 cards;
4. bugs;
5. features, tasks, and chores;
6. within a tier: numeric priority, then oldest creation time.

There is no persistent or in-memory resume sub-state. A pending resume is
derived on every iteration from an `awaiting_review` implementation whose
closed review carries a changes-needed verdict.

## 7. Startup contract

Before dispatch begins:

1. Load Orcha configuration and the agent registry.
2. Open the bdd workspace through the Go API. `Open` fails on a
   newer-than-supported schema; an older schema puts the handle in a
   schema-too-old state. Startup aborts in either case and tells the operator
   to upgrade (`bdd status --upgrade`); the daemon never migrates the schema
   itself as a side effect.
3. Require a clean primary checkout.
4. Open conversation and Director-session stores.
5. Ensure the project tmux session and managed LLM server are ready.
6. Run one full reconciliation pass (Sections 6 and 8).
7. Start the web server and the periodic reconciliation loop.

Startup aborts if bdd cannot be opened or queried. It never dispatches against
partially reconciled state.

## 8. Failure recovery

### Authoritative recovery inputs

Recovery uses only:

- the bdd card: status, labels, events, assignee, and `worktree` field;
- the Git worktree/branch and whether its head is already in `main`;
- the deterministic tmux window and whether its runtime process is healthy.

There is no assignment file. Agent and role selection persist as labels, the
worktree path persists on the card, and the window name derives from the card
ID.

### Recovery table

| Card state | Runtime/filesystem observation | Action |
|---|---|---|
| `open` | any stale window | Kill stale window; dispatch normally when a slot is free |
| `in_progress` implementation | healthy window | Adopt and continue monitoring |
| `in_progress` implementation | missing window; worktree has changes/commits | Spawn a fresh agent in the same worktree |
| `in_progress` implementation | missing window; no recoverable work | `ReleaseCard` (status `open`, assignee and `started_at` cleared, one audit event, atomic); remove the clean worktree and clear the card's `worktree` field via `UpdateCard{ClearWorktree}` |
| `awaiting_review` implementation | implementer window exists | Kill it; awaiting review needs no implementer process |
| `awaiting_review` implementation | no review card | Create it immediately (Section 5) |
| `awaiting_review` implementation | open/in-progress review | Dispatch or monitor the reviewer |
| `awaiting_review` implementation | closed changes-needed review | When a slot frees, set `in_progress` and spawn in the stored worktree |
| `awaiting_review` implementation | closed approved review, or self-test | Run finalization (Section 9) |
| `open` review | slot free | Claim and spawn reviewer |
| `in_progress` review | healthy window | Adopt and monitor |
| `in_progress` review | missing window | `ReleaseCard`; reviews carry no filesystem WIP |
| `closed` card | worktree still present | Remove the clean worktree and clear the card's `worktree` field |
| `in_progress` card + `human` | live window | Consume any review verdict first. Otherwise keep the window and sample its pane each pass, including after a daemon restart |
| previously parked `in_progress` card | label removed, pane changed | Keep the window and restart its idle clock |
| previously parked `in_progress` card | label removed, pane unchanged | Recycle the window and use missing-window recovery without counting a worker exit or writing a watchdog note. Input dialogs and Claude quota waits keep the window |
| any other card + `human` | any | Wait for the human without dispatching or deleting work |

If there is no parked pane sample, such as when the label was removed while
the daemon was down, ordinary supervision applies.

Dirty worktrees are never deleted automatically.

`ReleaseCard` is an existing bdd Go API operation with exactly these
semantics; it deliberately leaves the `worktree` field untouched, so the
daemon clears that field as a separate step only after it has actually removed
a clean worktree. Only the daemon releases cards — the bdd CLI intentionally
has no release subcommand, and agents never need one.

### Bounded failure handling

Process supervision remains necessary:

- an unchanged agent pane beyond the configured watchdog threshold is treated
  as a missing/abandoned runtime and reconciled through the table above. For
  an implementation card, the watchdog allows five idle recycles at the same
  worktree HEAD. If the next worker also exceeds the idle threshold at that
  HEAD, the daemon adds `human` with a note and keeps the window, claim and
  worktree. A changed HEAD, submission, escalation or daemon restart resets
  the allowance. Uncommitted edits, rate-limit recycles, provider-error
  recycles, un-park recycles and idle recycles where HEAD cannot be read leave
  the allowance unchanged;
- rate limits delay dispatch for that runtime without changing durable card
  state;
- a Claude worker stopped on its usage limit keeps its window, session and
  claim and waits for quota. This covers a turn that failed on the limit and a
  turn that Claude wrapped up normally after its "usage limit reached" notice;
  a wrap-up counts only once that turn has finished. The daemon sends one
  "go on" when usage is known to be below 100% and the limit is at least 5
  minutes old, and nothing if a new prompt or Claude's own auto-continuation
  already moved the session on;
- pending TUI input may be nudged by the runtime adapter;
- repeated spawn, worktree, or finalization failure is escalated with
  `HumanCard` and a diagnostic note.
- workers (implementer or reviewer) that disappear without progress are
  counted across claim/release cycles, whether they failed during bootstrap or
  exited later. At the same operation-failure cap, the daemon calls `HumanCard`
  before releasing, so the card stays out of ready dispatch. A dirty or ahead
  worktree, submission, or a consumed verdict resets the count; releases that
  follow a detected provider failure are not counted. The count is in memory,
  so a daemon restart also resets it. Removing `human` retries with a fresh
  count.

There are no special-case timers for "awaiting review with no review card" or
"ready review never dispatched": the daemon owns review creation and retries
every eligible card on every reconciliation iteration, so those states cannot
silently persist.

## 9. Crash-safe merge finalization

Finalization is derived from the persistent approved verdict (or
`orcha-selftest`) and Git:

1. Require a clean worker worktree and a clean primary checkout.
2. Resolve the worker branch head.
3. If that head is already an ancestor of local `main`, skip the merge and
   close the implementation card.
4. Otherwise run `git merge --ff-only`.
5. On success, close the implementation card (`CloseCard`).
6. On not-fast-forward, move the implementation to `in_progress` and spawn the
   implementer in the same worktree with instructions to rebase on local
   `main`. After repair, the implementer sets `awaiting_review` again and
   finalization retries; the approved verdict on the closed review card
   remains valid — no re-review.
7. On any unsafe or repeatedly failing condition, call `HumanCard` and
   preserve the worktree.

This is idempotent without any merge-sentinel label. If the daemon crashes
after the Git merge but before the bdd close, the next reconciliation sees the
branch head already in `main` and performs only the close (`CloseCard` itself
is idempotent).

Never bypass commit signing during implementation, repair, or finalization.

## 10. Agent contracts

All agents interact with bdd through the CLI only, with their identity
supplied via `BDD_ACTOR` (or `--actor`).

### Director

- Create complete cards with the bdd CLI directly:
  `bdd create "<plain prose title>" --type <t> --label role:<name>
  [--label agent:<name>] --parent <id> ...` — parents are attached atomically
  at create time, so a card is never observable in a ready state before its
  prerequisites are wired.
- Use bdd parents only for execution-blocking prerequisites; there is no
  nonblocking edge type and no dependency aliases.
- Use `blocked` / `deferred` for holds that should keep a card out of the
  automated loop.
- Never create review cards, claim cards, or set verdict labels.

### Implementer

- Do not claim the card; the daemon claimed it before kickoff.
- Work only in the provided worktree.
- Record substantive findings with `bdd note`.
- Verify changes and commit them.
- Signal submission only by `bdd update <id> --status awaiting_review`.
- Do not create or reopen review cards, apply verdict or merge labels, close
  the implementation, or merge the branch.
- Park only as a last resort when completion requires a human decision outside
  your authority. Check the card, notes, runes, docs and code and try to resolve
  the blocker within scope. For ordinary implementation choices, choose a
  sensible option, record it with `bdd note`, and continue. Uncertainty,
  failing tests, preferences and confirmation requests do not justify parking.
- Commit work in progress, then use `bdd human <id> "<question, what was
  tried, options, recommendation>"` as the last note and end the turn without
  submitting. If answered in the worker window, remove the label with
  `bdd update <id> --remove-label human` before continuing. Remove it only
  after an answer and read the card notes when resuming.

### Reviewer

- Do not claim or close the review card; the daemon owns lifecycle actions.
- Inspect the implementation as a coworker's change.
- Append actionable feedback to the review card with `bdd note`.
- Apply exactly one verdict: `bdd label add <review-id> review-approved` or
  `bdd label add <review-id> review-changes-needed`.
- Never review a review card.

## 11. Agent and role selection

- `role:<name>` selects the role. Cards with a role skip the classifier.
- `agent:<name>` selects a configured agent for an implementation or review
  card. An unknown name logs a warning and uses `default_agent`. Without an
  override, an implementation uses `default_agent`, and each review round
  uses the reviewer configured for the implementation's launched agent.
- The Director sets `agent:` only when the user explicitly asks for an agent.
- The dispatcher preserves `agent:` on the card and excludes it and all
  daemon-owned labels from review filter-label mirroring.

### Fallback agents

An agent may name a `fallback` agent and the config a `fallback_threshold`
(see [`config.md`](config.md#fallback-agents)).

- **Fresh launches only.** The daemon evaluates fallback when it starts a new
  implementation, each review round, a Reset Agent launch or a resume with a
  changed agent override.
- **Over the threshold.** An agent with a `fallback` is skipped when its usage
  (the higher of the 5-hour and 7-day percentages) is at or above the
  threshold, or while it is in a reactive rate-limit backoff. Unknown usage (a
  fetch error, or an opencode agent) never counts as over on its own. The chain
  is followed to the first agent that is not over, else to its last agent; the
  spawn then waits only if that agent is itself in backoff.
- **Launch records.** `runtime:`, `model:` and `effort:` describe the agent
  that launched. Unset model or effort fields clear their labels. A fallback
  records both `fallback-agent:` and `launched-fallback-for:`. A regular
  launch clears both. Adoption uses `launched-agent:` and preserves the
  launch records.
- **Resumes.** A changes-needed resume, merge repair or respawn keeps the
  launched agent unless a present `agent:` differs from the choice at the
  last launch. That choice comes from `launched-fallback-for:` on a fallback
  and `launched-agent:` otherwise. Clearing the override applies the default
  at the next fresh launch or Reset Agent. OpenCode session continuations
  keep their agent.
- **Launch races.** If the override value changes during preparation, the
  daemon discards the launch decision and retries on the next pass. The
  dashboard edit and final launch check share a lock.
- **Dashboard.** PATCH `/api/issue/{id}` accepts `{"agent":"<name>"}`. Choose
  Default or send `{"agent":""}` to clear the override. The API exposes the
  choice as `agentOverride` and the fallback's replaced agent as
  `fallbackFor`. Status, issue detail, and agent responses expose the latest
  launched agent as `launchedAgent` and a valid per-card review cap as
  `maxRoundsOverride`. The agent response exposes the card's runtime label as
  `launchedRuntime` for display. A pending choice leaves the launch metadata intact.
- **Directors.** Director sessions never fall back.

## 12. Removed 1.x mechanisms

The 2.0 implementer deletes these outright — none are ported, shimmed, or kept
for compatibility. This table is the only place the legacy vocabulary may be
mentioned.

| Removed 1.x mechanism | 2.0 replacement |
|---|---|
| Beads/Dolt tracker, `bd` CLI, `blocked_by` edge types, `bd create --deps` / `--graph` | bdd workspace; single parent/child blocking edge; `bdd create --parent` |
| `awaiting-review` mirror label | Query the `awaiting_review` status directly |
| `review-round-N` labels | Count verdict additions in the review card's audit events |
| `merge-ready` / `merge-completed` labels | Persistent verdict label + Git ancestry check |
| Agent-created/reused review cards | Daemon-owned `review-of:<id>` card |
| Review-title grammar (`[qa] [runtime:X] review <id>`) and meta-review resolution | Exact linkage label; meta-reviews forbidden |
| Title/description runtime tags and title parsing | `agent:<name>` / `role:<name>` labels only |
| Closed-review lookup / back-from-review priority tier | Direct `awaiting_review → in_progress` resume |
| `active-assignments.json` | bdd assignee + `worktree` field + labels + deterministic window names |
| `pendingResumes` / `QueuedResume` | Resume derived from the closed review's verdict each iteration |
| Persisted `LastSignalledDetail` | Idempotent reconciliation; a duplicate post-restart notice is acceptable |
| Watcher plus `resyncReady` | One periodic reconciliation query |
| Missing-review-card timer | Daemon creates the review card immediately |
| Ready-review stall timer | Reconciler retries every iteration or escalates a concrete failure |
| Boot-cycle recovery counter | Deterministic recovery plus bounded concrete-operation escalation |
| Direct tracker repair SQL | Public bdd lifecycle API (`ReleaseCard`, `ReopenCard`, `HumanCard`, …) |
| Role wisp cards / markdown role docs as agent bootstrap | bdd runes (`role/<name>`, `conventions/main`) |

Conversation capture, Director plan approval, the managed LLM lifecycle,
runtime adapters, signed Git commits, dirty-worktree protection, and the
global concurrency cap remain: they are orchestration concerns, not tracker
workarounds.

## 13. Core invariants

An Orcha 2.0 implementation is correct when:

- every `open` automated card is unassigned and has no `started_at`;
- every `in_progress` card has an assignee and either a healthy window or a
  recoverable worktree;
- every `awaiting_review` implementation has exactly one linked review card,
  unless it is a self-test;
- implementer windows do not remain alive during `awaiting_review`;
- a review card has at most one current verdict label and never has its
  implementation as a bdd parent;
- only the daemon creates, reopens, claims, or closes review cards;
- no dirty worktree is automatically removed;
- no card carrying `human` is automatically dispatched (bdd's readiness
  predicate enforces this at the source);
- merge finalization can replay after a crash without creating a merge commit
  or repeating destructive work;
- bdd is the only durable task/assignment state store.

## 14. Verified bdd surface map

Every operation this contract relies on, mapped to the bdd surface it uses.
The daemon side is the public Go API of the root `bdd` package; the agent side
is the `bdd` CLI.

| Contract need | Daemon (Go API) | Agents (CLI) |
|---|---|---|
| Open workspace, schema gate | `Open`, `SchemaVersions`, `Upgrade` | `bdd status [--upgrade]` (operator) |
| Create implementation card with parents/labels | — | `bdd create --type --priority --label --parent --worktree` (Director) |
| Create review card | `CreateCard` (Labels, Priority) | — |
| Ready queue | `ReadyCards` / `ExplainReady` | `bdd ready [--explain]` |
| List/inspect cards | `ListCards` (status/label filters), `GetCard` | `bdd list`, `bdd show`, `bdd search` |
| Claim | `ClaimCard` (atomic; `ErrClaimed` on race) | — (agents never claim) |
| Submit for review | — | `bdd update <id> --status awaiting_review` |
| Resume after changes-needed / repair | `UpdateCard{Status: in_progress}` (wip→wip) | — |
| Release an abandoned claim | `ReleaseCard` (clears assignee + `started_at`, atomic event) | — (no CLI subcommand exists; only the daemon releases) |
| Reopen closed review card | `ReopenCard` (done→open, clears assignee) | — |
| Close cards | `CloseCard` (idempotent) | — (agents never close) |
| Human escalation | `HumanCard` (atomic label + note) | `bdd human <id> [reason]` (human operator or implementer parking) |
| Verdict labels | `AddLabel` / `RemoveLabel` | `bdd label add` / `bdd label remove` |
| Worktree persistence | `UpdateCard{Worktree}` / `{ClearWorktree}` | `bdd update --worktree` (Director, optional) |
| Notes | `AddNote`, `Notes` | `bdd note`, `bdd show` |
| Audit events (round derivation) | `Events` | `bdd history` |
| Roles and conventions | `GetRune`, `ListRunes` | `bdd rune get`, `bdd prime` |

bdd's blocking model is a single parent/child edge kind (a frozen bdd design
decision): a parent must reach a done-category status before its children are
ready. There are no other edge types, and Orcha must not invent any.
