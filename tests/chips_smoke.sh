#!/usr/bin/env bash
# Smoke test for orcha-ovihpa: runtime/model/effort chips across the
# dashboard's backing APIs.
#
# This is hermetic and API-level only, per the card design note: DOM
# assertions are expensive to maintain for five chips with no JS test runner,
# so this script proves the three JSON payloads the dashboard renders from
# (GET /api/status, GET /api/agents, GET /api/issue/{id}) carry model/effort
# for a dispatched card, and that a card with no runtime: label reports an
# empty runtime (which every chip component already renders as nothing — see
# RuntimeChip/ModelChip/EffortChip in web_ui/dashboard/StatusBadge.jsx, which
# each `return null` on a falsy prop). The actual DOM rendering across the
# four surfaces (KanbanCard, AgentView header, AgentPane titlebar, IssueModal,
# DirectorSessionView titlebar) is verified manually against this same
# instance and the result is recorded in the card notes — never build browser
# automation infra for this.
#
# Runs against an isolated instance created under /tmp with its own bdd
# workspace and its own tmux session — never the live daemon, never the real
# repo workspace.
#
# Requirements: bdd, tmux, git, python3, curl, go (unless ORCHA_BIN is set).
#
# Environment overrides:
#   ORCHA_BIN   path to a pre-built orcha binary
#   KEEP        set to 1 to skip teardown (useful for debugging / manual pass)

set -euo pipefail

REPO_ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
# shellcheck source=lib/orcha_smoke.sh
source "${REPO_ROOT}/tests/lib/orcha_smoke.sh"

KEEP=${KEEP:-0}

smoke_init chips
smoke_install_cleanup_trap

# ---------------------------------------------------------------------------
step "preflight"
# ---------------------------------------------------------------------------
smoke_require bdd tmux git python3 curl
smoke_build_orcha

# ---------------------------------------------------------------------------
step "bootstrap isolated project $PROJECT_DIR"
# ---------------------------------------------------------------------------
smoke_orcha_init
smoke_write_fake_claude "${LOG_DIR}/bin" ready

smoke_role_rune programmer "[role] Programmer — smoke — Go implementation" \
  "Smoke-test role rune for programmer work."
smoke_role_rune qa "[role] QA — smoke — verification" \
  "Smoke-test role rune for reviewer work."
smoke_conventions_rune "Throwaway conventions for the chips smoke test."

# max-active=1: keeps the negative-case card (below) parked in Ready rather
# than dispatched. Dispatch writes runtime:/model:/effort: labels at launch, so the
# negative fixture must stay queued.
smoke_write_config 1 "$(smoke_fake_agent_yaml "${LOG_DIR}/bin")
    model: opus
    effort: high" 2s
note "config written: $CONFIG_PATH"

# ---------------------------------------------------------------------------
step "start 'orcha daemon' in detached tmux session $DAEMON_SESSION"
# ---------------------------------------------------------------------------
smoke_start_daemon

# ---------------------------------------------------------------------------
step "dispatch a card with explicit role and agent labels"
# ---------------------------------------------------------------------------
IMPL_ID=$(sbdd_create "Print a hello banner" \
  "Print hello from the chips smoke test." 2 \
  role:programmer agent:claude)
[[ -n "$IMPL_ID" ]] || fail "could not create the labeled card"
note "labeled card: $IMPL_ID"

smoke_wait_window "$IMPL_ID" 60
WIN_NAME=$(smoke_window_for "$IMPL_ID")
[[ -n "$WIN_NAME" ]] || fail "no dispatch window resolved for $IMPL_ID"
note "dispatched window: $WIN_NAME"

poll_until 20 1 "card $IMPL_ID to be in_progress" \
  sbdd_status_is "$IMPL_ID" in_progress

for label in role:programmer agent:claude runtime:claude model:opus effort:high; do
  poll_until 20 1 "$IMPL_ID to carry $label after launch" \
    sbdd_has_label "$IMPL_ID" "$label"
done
note "dispatch preserved role:/agent: and recorded runtime:/model:/effort:"

# ---------------------------------------------------------------------------
step "negative case: a card with no runtime: label"
# ---------------------------------------------------------------------------
# max-active=1 is already saturated by the dispatched card above, so this one
# is parked in Ready and never claimed/dispatched — the only state in which a
# card can still have zero role:/runtime:/model:/effort: labels (dispatch
# records launch metadata after spawning).
NO_RUNTIME_ID=$(sbdd_create "Untouched card, no runtime label" \
  "Exists only to prove the API/chip omit a runtime with no runtime: label." 3)
[[ -n "$NO_RUNTIME_ID" ]] || fail "could not create the no-runtime card"
note "no-runtime card: $NO_RUNTIME_ID"

# Give the daemon a couple of reconcile passes' worth of time, then confirm it
# really was left alone (no labels added, still open) before asserting on it.
sleep 5
NO_RUNTIME_STATUS=$(sbdd_status "$NO_RUNTIME_ID")
[[ "$NO_RUNTIME_STATUS" == "open" ]] \
  || fail "no-runtime card $NO_RUNTIME_ID expected to stay 'open' (max-active saturated), got '$NO_RUNTIME_STATUS'"
for prefix in runtime: model: effort: role:; do
  if sbdd show "$NO_RUNTIME_ID" --json | python3 -c "
import json,sys
labels = json.load(sys.stdin).get('labels', [])
sys.exit(0 if any(l.startswith(sys.argv[1]) for l in labels) else 1)" "$prefix"; then
    fail "no-runtime card $NO_RUNTIME_ID unexpectedly carries a $prefix label"
  fi
done
note "no-runtime card confirmed untouched: status=open, no role:/runtime:/model:/effort: labels"

# ---------------------------------------------------------------------------
step "GET /api/status carries model/effort for the dispatched card"
# ---------------------------------------------------------------------------
STATUS_RESP=$(curl -fsS -m 10 "${API_BASE}/api/status") \
  || fail "curl GET /api/status failed"

python3 - "$STATUS_RESP" "$IMPL_ID" <<'PYEOF' \
  || { printf '%s\n' "$STATUS_RESP" >&2; fail "GET /api/status did not carry model/effort for $IMPL_ID"; }
import json, sys
resp, want_id = json.loads(sys.argv[1]), sys.argv[2]
groups = resp.get("issues", {})
found = None
for col in groups.values():
    for issue in col:
        if issue.get("id") == want_id:
            found = issue
if found is None:
    sys.exit("card %s not present in any /api/status column" % want_id)
if found.get("agentOverride") != "claude":
    sys.exit("agentOverride = %r, want 'claude'" % found.get("agentOverride"))
if found.get("runtime") != "claude":
    sys.exit("runtime = %r, want 'claude'" % found.get("runtime"))
if found.get("model") != "opus":
    sys.exit("model = %r, want 'opus'" % found.get("model"))
if found.get("effort") != "high":
    sys.exit("effort = %r, want 'high'" % found.get("effort"))
print("  · /api/status: id=%s runtime=%s model=%s effort=%s" % (
    found["id"], found["runtime"], found["model"], found["effort"]))
PYEOF
note "acceptance #3 (status): runtime/model/effort present"

python3 - "$STATUS_RESP" "$NO_RUNTIME_ID" <<'PYEOF' \
  || { printf '%s\n' "$STATUS_RESP" >&2; fail "GET /api/status runtime handling wrong for $NO_RUNTIME_ID"; }
import json, sys
resp, want_id = json.loads(sys.argv[1]), sys.argv[2]
groups = resp.get("issues", {})
found = None
for col in groups.values():
    for issue in col:
        if issue.get("id") == want_id:
            found = issue
if found is None:
    sys.exit("card %s not present in any /api/status column" % want_id)
if found.get("runtime"):
    sys.exit("runtime = %r, want empty (no runtime: label)" % found.get("runtime"))
if found.get("model"):
    sys.exit("model = %r, want absent/empty (no model: label)" % found.get("model"))
if found.get("effort"):
    sys.exit("effort = %r, want absent/empty (no effort: label)" % found.get("effort"))
print("  · /api/status: id=%s has no runtime/model/effort, as expected" % found["id"])
PYEOF
note "acceptance #8 (status, API level): no runtime: label -> empty runtime/model/effort"

# ---------------------------------------------------------------------------
step "GET /api/agents carries model/effort for the dispatched card"
# ---------------------------------------------------------------------------
AGENTS_RESP=$(curl -fsS -m 10 "${API_BASE}/api/agents") \
  || fail "curl GET /api/agents failed"

python3 - "$AGENTS_RESP" "$IMPL_ID" <<'PYEOF' \
  || { printf '%s\n' "$AGENTS_RESP" >&2; fail "GET /api/agents did not carry model/effort for $IMPL_ID"; }
import json, sys
resp, want_id = json.loads(sys.argv[1]), sys.argv[2]
agents = resp if isinstance(resp, list) else resp.get("agents", [])
found = next((a for a in agents if a.get("card_id") == want_id or a.get("issueId") == want_id), None)
if found is None:
    sys.exit("card %s not present in /api/agents (agents: %r)" % (want_id, agents))
if found.get("agentOverride") != "claude":
    sys.exit("agentOverride = %r, want 'claude'" % found.get("agentOverride"))
if found.get("runtime") != "claude":
    sys.exit("runtime = %r, want 'claude'" % found.get("runtime"))
if found.get("model") != "opus":
    sys.exit("model = %r, want 'opus'" % found.get("model"))
if found.get("effort") != "high":
    sys.exit("effort = %r, want 'high'" % found.get("effort"))
print("  · /api/agents: card_id=%s runtime=%s model=%s effort=%s" % (
    want_id, found["runtime"], found["model"], found["effort"]))
PYEOF
note "acceptance #3 (agents): runtime/model/effort present"

# ---------------------------------------------------------------------------
step "GET /api/issue/{id} carries model/effort for the dispatched card"
# ---------------------------------------------------------------------------
ISSUE_RESP=$(curl -fsS -m 10 "${API_BASE}/api/issue/${IMPL_ID}") \
  || fail "curl GET /api/issue/${IMPL_ID} failed"

python3 - "$ISSUE_RESP" <<'PYEOF' \
  || { printf '%s\n' "$ISSUE_RESP" >&2; fail "GET /api/issue/${IMPL_ID} did not carry model/effort"; }
import json, sys
data = json.loads(sys.argv[1])
if data.get("agentOverride") != "claude":
    sys.exit("agentOverride = %r, want 'claude'" % data.get("agentOverride"))
if data.get("runtime") != "claude":
    sys.exit("runtime = %r, want 'claude'" % data.get("runtime"))
if data.get("model") != "opus":
    sys.exit("model = %r, want 'opus'" % data.get("model"))
if data.get("effort") != "high":
    sys.exit("effort = %r, want 'high'" % data.get("effort"))
print("  · /api/issue: runtime=%s model=%s effort=%s" % (
    data["runtime"], data["model"], data["effort"]))
PYEOF
note "acceptance #3 (issue detail): runtime/model/effort present"

NO_RUNTIME_ISSUE_RESP=$(curl -fsS -m 10 "${API_BASE}/api/issue/${NO_RUNTIME_ID}") \
  || fail "curl GET /api/issue/${NO_RUNTIME_ID} failed"

python3 - "$NO_RUNTIME_ISSUE_RESP" <<'PYEOF' \
  || { printf '%s\n' "$NO_RUNTIME_ISSUE_RESP" >&2; fail "GET /api/issue/${NO_RUNTIME_ID} runtime handling wrong"; }
import json, sys
data = json.loads(sys.argv[1])
if data.get("runtime"):
    sys.exit("runtime = %r, want empty (no runtime: label)" % data.get("runtime"))
if data.get("model"):
    sys.exit("model = %r, want absent/empty (no model: label)" % data.get("model"))
if data.get("effort"):
    sys.exit("effort = %r, want absent/empty (no effort: label)" % data.get("effort"))
print("  · /api/issue: no runtime/model/effort, as expected")
PYEOF
note "acceptance #8 (issue detail, API level): no runtime: label -> empty runtime/model/effort"

# ---------------------------------------------------------------------------
printf '\nSMOKE OK — %d steps passed.\nDaemon log: %s\n' "$STEP" "$DAEMON_LOG"
printf 'Dashboard: %s  (KEEP=1 to leave it running for a manual DOM pass)\n' "$API_BASE"
