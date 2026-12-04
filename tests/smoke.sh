#!/usr/bin/env bash
# End-to-end smoke test for the orcha 2.0 daemon reconciliation loop.
#
# This test is hermetic: it drives a *fake* claude runtime so every lifecycle
# transition is made deliberately by the harness through the bdd CLI, exactly
# as docs/WORKFLOW.md specifies an agent would. The real-agent dogfood path is
# covered separately by cmd/orcha-e2e. Everything runs against an isolated
# instance created under /tmp with its own bdd workspace and its own tmux
# session — never the live daemon and never the real repo workspace.
#
# What it exercises:
#   1. `orcha init` bootstraps a throwaway project (bdd workspace + git repo).
#   2. `orcha daemon` (detached tmux window) reconciles bdd every pass.
#   3. A card labeled `role:programmer` / `runtime:claude` is claimed and
#      dispatched into a tmux window named '[programmer] <card-id> ...'.
#   4. The dispatched pane shows the 2.0 implementer kickoff prompt (rune
#      preamble, `bdd show <id>`, the awaiting_review submission contract), and
#      every bdd command in it is scoped to the project workspace.
#   5. Submitting (`bdd update <id> --status awaiting_review`) kills the
#      implementer window and makes the daemon create exactly one review card
#      labeled `review-of:<id>`, with the reviewer role/runtime labels.
#   6. A `review-approved` verdict makes the daemon close the review card,
#      merge-finalize the implementation, and close it.
#   7. The closed card's worktree is swept and its worktree field cleared.
#   8. A card with no `role:` / `runtime:` labels is routed by the local-LLM
#      classifier, which persists its choice as labels.
#
# Requirements: bdd, tmux, git, python3, curl, go (unless ORCHA_BIN is set).
# Step 8 additionally needs a reachable llama-server; it is skipped when the
# endpoint is not up.
#
# Environment overrides:
#   ORCHA_BIN        path to a pre-built orcha binary
#   LLAMA_URL        LLM base-url (default: http://127.0.0.1:8083)
#   CLASSIFIER_MODEL llm.model for the classifier (default: gemma-4-e4b)
#   KEEP             set to 1 to skip teardown (useful for debugging)
#
# Exit code: 0 if every numbered step passes; non-zero pinpointing the first
# step that fails.

set -euo pipefail

REPO_ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
# shellcheck source=lib/orcha_smoke.sh
source "${REPO_ROOT}/tests/lib/orcha_smoke.sh"

LLAMA_URL=${LLAMA_URL:-http://127.0.0.1:8083}
CLASSIFIER_MODEL=${CLASSIFIER_MODEL:-gemma-4-e4b}
KEEP=${KEEP:-0}

smoke_init smoke
smoke_install_cleanup_trap

# ---------------------------------------------------------------------------
step "preflight"
# ---------------------------------------------------------------------------
smoke_require bdd tmux git python3 curl
smoke_build_orcha

CLASSIFIER_AVAILABLE=1
if ! curl -fsS -m 3 "${LLAMA_URL}/v1/models" >/dev/null 2>&1; then
  CLASSIFIER_AVAILABLE=0
  note "llama endpoint not reachable at ${LLAMA_URL} — the classifier step will be skipped"
fi

# ---------------------------------------------------------------------------
step "bootstrap isolated project $PROJECT_DIR"
# ---------------------------------------------------------------------------
smoke_orcha_init
smoke_write_fake_claude "${LOG_DIR}/bin" ready

# Roles are runes in 2.0. The daemon's discoverer only needs them for the
# classifier fallback, but a realistic project has them.
smoke_role_rune programmer "[role] Programmer — smoke — Go implementation" \
  "Smoke-test role rune for programmer work."
smoke_role_rune qa "[role] QA — smoke — verification" \
  "Smoke-test role rune for reviewer work."
smoke_role_rune artist "[role] Artist — smoke — pixel art" \
  "Smoke-test role rune for sprite and image work."
smoke_conventions_rune "Throwaway conventions for the orcha daemon smoke test."

POLL_INTERVAL=2s
smoke_write_config 1 "$(smoke_fake_agent_yaml "${LOG_DIR}/bin")" "$POLL_INTERVAL"
note "config written: $CONFIG_PATH (poll-interval=$POLL_INTERVAL)"

# ---------------------------------------------------------------------------
step "start 'orcha daemon' in detached tmux session $DAEMON_SESSION"
# ---------------------------------------------------------------------------
smoke_start_daemon

# ---------------------------------------------------------------------------
step "labeled card is claimed and dispatched to a [programmer] window"
# ---------------------------------------------------------------------------
IMPL_ID=$(sbdd_create "Print a hello banner" \
  "Print hello from the orcha daemon smoke test." 2 \
  role:programmer runtime:claude)
[[ -n "$IMPL_ID" ]] || fail "could not create the implementation card"
note "implementation card: $IMPL_ID"

smoke_wait_window "$IMPL_ID" 60
WIN_NAME=$(smoke_window_for "$IMPL_ID")
[[ -n "$WIN_NAME" ]] || fail "no dispatch window resolved for $IMPL_ID"
note "dispatched window: $WIN_NAME"

case "$WIN_NAME" in
  "[programmer] ${IMPL_ID}"*) ;;
  *) fail "window '$WIN_NAME' does not follow '[programmer] ${IMPL_ID} ...'" ;;
esac

smoke_wait_log "msg=impl.dispatched.*card=${IMPL_ID}" \
  "daemon to log impl.dispatched for $IMPL_ID" 30

# The daemon claims before spawning; the card must be in_progress with an
# assignee (2.0 invariant: agents never claim).
poll_until 20 1 "card $IMPL_ID to be in_progress" \
  sbdd_status_is "$IMPL_ID" in_progress
ASSIGNEE=$(sbdd_field "$IMPL_ID" assignee)
[[ -n "$ASSIGNEE" ]] || fail "daemon dispatched $IMPL_ID without claiming it (empty assignee)"
WORKTREE=$(sbdd_field "$IMPL_ID" worktree)
[[ -n "$WORKTREE" ]] || fail "daemon did not persist a worktree path on $IMPL_ID"
smoke_assert_worker_cwd "$IMPL_ID" "$WORKTREE"
note "claimed by '$ASSIGNEE'; worktree persisted at $WORKTREE"

# ---------------------------------------------------------------------------
step "dispatched pane shows the 2.0 implementer kickoff prompt"
# ---------------------------------------------------------------------------
PANE_DUMP="${LOG_DIR}/pane-${IMPL_ID}.txt"
wait_for 60 2000 "the kickoff prompt to reach the pane of $WIN_NAME" \
  bash -c "tmux capture-pane -t '${TARGET_SESSION}:${WIN_NAME}' -p -S -2000 >'$PANE_DUMP' 2>&1 \
           && grep -qF '$IMPL_ID' '$PANE_DUMP'"
note "kickoff prompt reached the pane (dump: $PANE_DUMP)"

# tmux pane capture wraps and truncates long lines, so assert against the
# verbatim prompt the fake runtime archived from its stdin instead.
KICKOFF_FILE=$(smoke_kickoff_file "$WORKTREE")
wait_for 30 1000 "the fake runtime to archive the kickoff prompt" \
  test -s "$KICKOFF_FILE"

for needle in \
    "bdd rune get role/programmer" \
    "bdd rune get conventions/main" \
    "bdd show ${IMPL_ID}" \
    "bdd update ${IMPL_ID} --status awaiting_review" \
    "do not claim it yourself"; do
  grep -qF "$needle" "$KICKOFF_FILE" \
    || { cat "$KICKOFF_FILE" >&2; fail "kickoff prompt is missing: $needle"; }
  note "kickoff contains: $needle"
done

# Every tracker command the agent is told to run must invoke the 2.0 CLI. The
# pre-2.0 binary name is derived from BDD_CLI rather than spelled out, so this
# check stays honest without the suite naming the retired tooling.
LEGACY_CLI="${BDD_CLI%d}"
if grep -qE "(^|[^A-Za-z0-9_-])${LEGACY_CLI}[[:space:]]" "$KICKOFF_FILE"; then
  cat "$KICKOFF_FILE" >&2
  fail "kickoff prompt invokes the pre-2.0 tracker CLI"
fi
note "every tracker command in the prompt uses ${BDD_CLI}"

# An implementer sets exactly one thing: the card's status. It is never told to
# add labels — verdict and merge labels belong to the reviewer and the daemon.
if grep -qF -- "--add-label" "$KICKOFF_FILE"; then
  cat "$KICKOFF_FILE" >&2
  fail "kickoff prompt tells the implementer to add labels"
fi
note "the prompt asks for no label mutations"

# The agent's cwd is a worktree outside the project directory, and bdd
# resolves its workspace by walking upward from cwd with no per-command
# override — so if the agent process cannot see a correctly-valued
# BDD_WORKSPACE, its very first bdd command fails, it never loads its role
# rune, never reads its card, and never submits; the card sits in wip until
# stuck-detection reaps it. Assert on the process environment the fake
# runtime actually observed, not on prompt text: that is where correctness
# now lives after the BDD_WORKSPACE cutover (orcha-zx6f4a).
WORKSPACE_FILE=$(smoke_workspace_file "$WORKTREE")
wait_for 30 1000 "the fake runtime to archive BDD_WORKSPACE" \
  test -e "$WORKSPACE_FILE"

GOT_WORKSPACE=$(cat "$WORKSPACE_FILE")
if [[ -z "$GOT_WORKSPACE" ]]; then
  cat "$WORKSPACE_FILE" >&2
  fail "agent process did not inherit BDD_WORKSPACE (archived value is empty)"
fi
WANT_WORKSPACE=$(realpath "$PROJECT_DIR")
GOT_WORKSPACE_REAL=$(realpath "$GOT_WORKSPACE" 2>/dev/null || printf '%s' "$GOT_WORKSPACE")
if [[ "$GOT_WORKSPACE_REAL" != "$WANT_WORKSPACE" ]]; then
  cat "$WORKSPACE_FILE" >&2
  fail "agent process saw BDD_WORKSPACE=$GOT_WORKSPACE (realpath $GOT_WORKSPACE_REAL), want $WANT_WORKSPACE"
fi
note "agent process inherited BDD_WORKSPACE=$GOT_WORKSPACE_REAL"

# Cheap guard against a partial revert of orcha-zx6f4a: the kickoff prompt
# should carry no --workspace flags now that scoping happens via env var.
if grep -qF -- "--workspace" "$KICKOFF_FILE"; then
  cat "$KICKOFF_FILE" >&2
  fail "kickoff prompt still contains --workspace"
fi
note "kickoff prompt carries no --workspace flags"

# ---------------------------------------------------------------------------
step "submit for review → implementer window killed, one review card created"
# ---------------------------------------------------------------------------
# This is the implementer's only lifecycle action (docs/WORKFLOW.md §10).
sbdd update "$IMPL_ID" --status awaiting_review >/dev/null \
  || fail "bdd update $IMPL_ID --status awaiting_review failed"
note "submitted $IMPL_ID for review"

smoke_wait_no_window "$WIN_NAME" 60
smoke_wait_log "msg=awaiting_review.window_killed.*card=${IMPL_ID}" \
  "daemon to kill the implementer window for $IMPL_ID" 45

smoke_wait_log "msg=review.created.*impl=${IMPL_ID}" \
  "daemon to create the review card for $IMPL_ID" 45
REVIEW_ID=$(sbdd_review_card "$IMPL_ID")
[[ -n "$REVIEW_ID" ]] || fail "no card labeled review-of:${IMPL_ID} exists"
note "review card: $REVIEW_ID"

REVIEW_COUNT=$(sbdd list --label "review-of:${IMPL_ID}" --all --json \
  | python3 -c 'import json,sys; print(len(json.load(sys.stdin)))')
[[ "$REVIEW_COUNT" -eq 1 ]] \
  || fail "expected exactly 1 review card for $IMPL_ID, got $REVIEW_COUNT"

# programmer work is reviewed by qa (dispatch.defaultReviewerRoles).
sbdd_has_label "$REVIEW_ID" "role:qa" \
  || fail "review card $REVIEW_ID is missing the role:qa label"
note "review card carries role:qa"

# A review card must never have the implementation as a bdd parent.
PARENTS=$(sbdd show "$REVIEW_ID" --json \
  | python3 -c 'import json,sys; print(",".join(json.load(sys.stdin).get("parents") or []))')
[[ "$PARENTS" != *"$IMPL_ID"* ]] \
  || fail "review card $REVIEW_ID has $IMPL_ID as a parent; linkage must be the label only"
note "review card has no parent edge to the implementation"

# ---------------------------------------------------------------------------
step "reviewer window spawns and survives a subsequent reconcile pass"
# ---------------------------------------------------------------------------
# Regression coverage for orcha-ufuft6: the review card's title embeds the
# implementation ID ("Review <implID>: <title>"), so its window name also
# carries that token as a standalone field, e.g. '[qa] <REVIEW_ID> Review
# <IMPL_ID>: ...'. Before the fix, the dispatcher's awaiting_review recovery
# rule matched that token against IMPL_ID and killed the reviewer window on
# the very next pass, looping forever. Bind-by-CardID must keep this window
# alive across at least one more reconcile pass.
smoke_wait_window "$REVIEW_ID" 60
smoke_assert_worker_cwd "$REVIEW_ID" "$WORKTREE"
REVIEW_WIN=$(smoke_window_for "$REVIEW_ID")
[[ -n "$REVIEW_WIN" ]] || fail "no reviewer window resolved for $REVIEW_ID"
note "reviewer window: $REVIEW_WIN"

# The window name is capped at 80 chars (tmux.maxWindowNameLen), and this
# harness's card IDs carry a uniqueness suffix long enough that the embedded
# impl ID token can be truncated away. When it survives truncation, note it;
# either way the assertions below (window persists across a pass, no repeat
# awaiting_review.window_killed, no second review) are what prove the fix.
case "$REVIEW_WIN" in
  *"$IMPL_ID"*) note "reviewer window name embeds the implementation ID, as expected: $REVIEW_WIN" ;;
  *) note "reviewer window name truncated before the embedded implementation ID token (window name cap): $REVIEW_WIN" ;;
esac

KILLED_BEFORE=$(smoke_count_log "msg=awaiting_review.window_killed.*card=${IMPL_ID}")

# Let at least one more reconcile pass (dispatch.poll-interval=$POLL_INTERVAL) run.
sleep 5

[[ "$(smoke_window_for "$REVIEW_ID")" == "$REVIEW_WIN" ]] \
  || fail "reviewer window for $REVIEW_ID disappeared or was respawned after a reconcile pass"
note "reviewer window survived a subsequent reconcile pass"

KILLED_AFTER=$(smoke_count_log "msg=awaiting_review.window_killed.*card=${IMPL_ID}")
[[ "$KILLED_AFTER" -eq "$KILLED_BEFORE" ]] \
  || fail "daemon killed a window for $IMPL_ID again after the reviewer window spawned (window-kill loop reproduced)"
note "no further awaiting_review.window_killed for $IMPL_ID (loop did not reproduce)"

REVIEW_COUNT=$(sbdd list --label "review-of:${IMPL_ID}" --all --json \
  | python3 -c 'import json,sys; print(len(json.load(sys.stdin)))')
[[ "$REVIEW_COUNT" -eq 1 ]] \
  || fail "expected exactly 1 review card for $IMPL_ID after the extra pass, got $REVIEW_COUNT"
note "still exactly 1 review card for $IMPL_ID; no second review spawned"

# ---------------------------------------------------------------------------
step "approve → review card closed, implementation finalized and closed"
# ---------------------------------------------------------------------------
sbdd label add "$REVIEW_ID" review-approved >/dev/null \
  || fail "bdd label add $REVIEW_ID review-approved failed"
note "applied review-approved to $REVIEW_ID"

smoke_wait_log "msg=review.verdict_consumed.*review=${REVIEW_ID}" \
  "daemon to consume the verdict on $REVIEW_ID" 60
poll_until 60 2 "review card $REVIEW_ID to be closed" \
  sbdd_status_is "$REVIEW_ID" closed
note "review card closed by the daemon"

smoke_wait_log "msg=card.closed.*card=${IMPL_ID}" \
  "daemon to close the implementation $IMPL_ID" 60
poll_until 30 2 "implementation $IMPL_ID to be closed" \
  sbdd_status_is "$IMPL_ID" closed
note "implementation closed by the daemon (agents never close)"

# ---------------------------------------------------------------------------
step "closed card's worktree is swept and its worktree field cleared"
# ---------------------------------------------------------------------------
poll_until 90 5 "the worktree field on $IMPL_ID to be cleared" \
  sbdd_field_empty "$IMPL_ID" worktree
[[ ! -d "$WORKTREE" ]] || fail "worktree $WORKTREE still exists after the card closed"
note "worktree swept: $WORKTREE"

# ---------------------------------------------------------------------------
step "unlabeled card is classified and its role/runtime persisted as labels"
# ---------------------------------------------------------------------------
if [[ "$CLASSIFIER_AVAILABLE" != "1" ]]; then
  note "SKIP: llama endpoint unreachable at ${LLAMA_URL}"
else
  ART_ID=$(sbdd_create "Draw a sprite for a goblin" \
    "32x32 PNG of a goblin for the platformer." 2)
  [[ -n "$ART_ID" ]] || fail "could not create the unlabeled card"
  note "unlabeled card: $ART_ID"

  # Classifier round-trip plus a reconciliation pass: allow 90s.
  smoke_wait_window "$ART_ID" 90
  ART_WIN=$(smoke_window_for "$ART_ID")
  note "classifier dispatched to window: $ART_WIN"

  ART_ROLE=$(sbdd show "$ART_ID" --json | python3 -c '
import json, sys
labels = json.load(sys.stdin).get("labels", [])
print(next((l.split(":", 1)[1] for l in labels if l.startswith("role:")), ""))')
  [[ -n "$ART_ROLE" ]] \
    || fail "classifier did not persist a role: label on $ART_ID"
  sbdd show "$ART_ID" --json | python3 -c '
import json, sys
labels = json.load(sys.stdin).get("labels", [])
sys.exit(0 if any(l.startswith("runtime:") for l in labels) else 1)' \
    || fail "classifier did not persist a runtime: label on $ART_ID"
  note "classifier persisted role:${ART_ROLE} and a runtime: label"

  case "$ART_WIN" in
    "[${ART_ROLE}] ${ART_ID}"*) ;;
    *) fail "window '$ART_WIN' does not match the persisted role '$ART_ROLE'" ;;
  esac
fi

# ---------------------------------------------------------------------------
printf '\nSMOKE OK — %d steps passed.\nDaemon log: %s\n' "$STEP" "$DAEMON_LOG"
