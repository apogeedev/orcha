#!/usr/bin/env bash
# Smoke test: orcha init → orcha setup → orcha daemon bootstrap path.
#
# Exercises, against an isolated /tmp instance with its own bdd workspace and
# its own tmux session (never the live daemon):
#   1. `orcha init` writes .orcha/config.yaml, .orcha/.gitignore, and a bdd
#      workspace at .bdd/bdd.sqlite, and prints the `Run `orcha setup`` hint
#      without the legacy `Next steps:` block.
#   2. `orcha daemon` before setup fails fast with the friendly hint.
#   3. The bdd workspace needs no custom schema: `awaiting_review` is a
#      built-in status and `task` a built-in type.
#   4. `orcha setup --yes` creates the four canonical role runes
#      (role/director, role/programmer, role/it, role/qa) and the
#      conventions/main rune.
#   5. `bdd rune get conventions/main` returns the conventions rune.
#   6. `orcha daemon` stays alive for ≥10 seconds after setup.
#   7. Re-running `orcha setup --yes` is idempotent: roles and conventions
#      report ✓ and the role-rune count stays at 4.
#   8. ROLES.md round-trip: modify ROLES.md, delete the role runes, re-run
#      setup, and confirm the runes were re-hydrated from the file.
#
# Requirements: bdd, git, tmux, python3, go (unless ORCHA_BIN is set).
#
# Environment overrides:
#   ORCHA_BIN   path to a pre-built orcha binary (default: built from source)
#   KEEP        set to 1 to skip teardown (useful for debugging)
#
# Exit code: 0 = all steps passed; non-zero prints which step failed.

set -euo pipefail

REPO_ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
# shellcheck source=lib/orcha_smoke.sh
source "${REPO_ROOT}/tests/lib/orcha_smoke.sh"

KEEP=${KEEP:-0}

smoke_init bootstrap
smoke_install_cleanup_trap

# ---------------------------------------------------------------------------
step "preflight"
# ---------------------------------------------------------------------------
smoke_require bdd git tmux python3
smoke_start_tmux
smoke_build_orcha

# ---------------------------------------------------------------------------
step "orcha init in fresh project $PROJECT_DIR"
# ---------------------------------------------------------------------------
mkdir -p "$PROJECT_DIR"
INIT_OUT=$( cd "$PROJECT_DIR" && "$ORCHA_BIN" init \
              --name "$PROJECT_NAME" \
              --llama-url "${LLAMA_URL:-http://127.0.0.1:8083}" \
              2>"${LOG_DIR}/init.stderr" ) \
  || { cat "${LOG_DIR}/init.stderr" >&2; fail "orcha init exited non-zero"; }

note "init output: $INIT_OUT"

echo "$INIT_OUT" | grep -qF 'Run `orcha setup`' \
  || fail "orcha init stdout does not contain the 'Run \`orcha setup\`' hint"
if echo "$INIT_OUT" | grep -qF 'Next steps:'; then
  fail "orcha init stdout still contains the legacy 'Next steps:' block"
fi

[[ -f "$CONFIG_PATH" ]] || fail "orcha init did not write .orcha/config.yaml"
[[ -f "${PROJECT_DIR}/.bdd/bdd.sqlite" ]] \
  || fail "orcha init did not create the bdd workspace at .bdd/bdd.sqlite"
note "bdd workspace created at .bdd/bdd.sqlite"

GITIGNORE="${PROJECT_DIR}/.orcha/.gitignore"
grep -qF 'conversation_history/' "$GITIGNORE" \
  || fail ".orcha/.gitignore does not contain 'conversation_history/'"
grep -qF 'director_sessions/' "$GITIGNORE" \
  || fail ".orcha/.gitignore does not contain 'director_sessions/'"
note ".gitignore has the runtime directory entries"

# The daemon's worktree manager needs a repo with an initial commit.
( cd "$PROJECT_DIR" \
    && git init -q \
    && git add . \
    && git -c user.email=smoke@test -c user.name=smoke \
         commit -q -m "smoke: bootstrap" )
note "orcha init OK"

# ---------------------------------------------------------------------------
step "bdd workspace needs no custom schema registration"
# ---------------------------------------------------------------------------
# 1.x registered a custom 'awaiting_review' status and a custom 'role' type in
# the tracker. In 2.0 the status is built into bdd and roles are runes, so the
# workspace must be usable as shipped.
sbdd statuses --json \
  | python3 -c '
import json, sys
rows = json.load(sys.stdin)
by_name = {r["name"]: r for r in rows}
row = by_name.get("awaiting_review")
if row is None:
    sys.exit("awaiting_review is not a bdd status")
if not row.get("built_in"):
    sys.exit("awaiting_review is not built-in")
if row.get("category") != "wip":
    sys.exit("awaiting_review category is %r, want wip" % row.get("category"))
' || fail "bdd does not provide awaiting_review as a built-in wip status"
note "awaiting_review is a built-in wip-category bdd status"

sbdd types --json \
  | python3 -c '
import json, sys
names = {r["name"] for r in json.load(sys.stdin)}
missing = {"task", "bug", "feature", "chore"} - names
if missing:
    sys.exit("missing built-in card types: %s" % sorted(missing))
' || fail "bdd is missing the built-in card types orcha dispatches"
note "built-in card types present; no custom type registration needed"

# ---------------------------------------------------------------------------
step "orcha daemon before setup fails fast with the 'Run \`orcha setup\`' hint"
# ---------------------------------------------------------------------------
DAEMON_PRE_OUT=$( cd "$PROJECT_DIR" && "$ORCHA_BIN" daemon 2>&1 || true )
note "daemon pre-setup output: $DAEMON_PRE_OUT"

echo "$DAEMON_PRE_OUT" | grep -qF 'Run `orcha setup`' \
  || fail "daemon did not print the 'Run \`orcha setup\`' hint before setup; got: $DAEMON_PRE_OUT"

if ( cd "$PROJECT_DIR" && "$ORCHA_BIN" daemon >/dev/null 2>&1 ); then
  fail "daemon exited 0 before setup (expected non-zero exit)"
fi
note "daemon fails fast as expected"

# ---------------------------------------------------------------------------
step "orcha setup --yes (auto-accept roles + conventions; skip model pull)"
# ---------------------------------------------------------------------------
SETUP_OUT=$( cd "$PROJECT_DIR" && "$ORCHA_BIN" setup --yes 2>"${LOG_DIR}/setup.stderr" ) \
  || { cat "${LOG_DIR}/setup.stderr" >&2; fail "orcha setup --yes exited non-zero"; }

note "setup output:"
printf '%s\n' "$SETUP_OUT" | sed 's/^/    /'

# ---------------------------------------------------------------------------
step "bdd has all four canonical role runes"
# ---------------------------------------------------------------------------
# Roles are runes in 2.0 (`role/<tag>`, kind `role`), never cards.
role_rune_keys() {
  sbdd rune list --kind role --json \
    | python3 -c 'import json,sys; [print(r["key"]) for r in json.load(sys.stdin)]'
}

ROLE_KEYS=$(role_rune_keys)
note "role runes: $(printf '%s' "$ROLE_KEYS" | tr '\n' ' ')"
for tag in director programmer it qa; do
  printf '%s\n' "$ROLE_KEYS" | grep -qxF "role/${tag}" \
    || fail "role rune 'role/${tag}' not found after setup"
  note "role rune present: role/${tag}"
done

# ---------------------------------------------------------------------------
step "orcha setup --yes created the conventions/main bdd rune"
# ---------------------------------------------------------------------------
sbdd rune get conventions/main >/dev/null 2>&1 \
  || fail "conventions/main rune not found after setup"
note "conventions/main rune verified"

# ---------------------------------------------------------------------------
step "orcha daemon stays alive for at least 10 seconds after setup"
# ---------------------------------------------------------------------------
# `orcha init` writes manage-server: true; a smoke run must never download a
# model or spawn llama-server, so turn server management off before booting.
python3 - "$CONFIG_PATH" <<'PYEOF'
import sys
path = sys.argv[1]
with open(path) as f:
    text = f.read()
if "manage-server: true" not in text:
    sys.exit("expected 'manage-server: true' in the generated config")
with open(path, "w") as f:
    f.write(text.replace("manage-server: true", "manage-server: false", 1))
PYEOF
note "llm.manage-server disabled for the smoke run"

smoke_commit "smoke: after orcha setup"

( cd "$PROJECT_DIR" && exec "$ORCHA_BIN" daemon --web-addr 127.0.0.1:0 >"$DAEMON_LOG" 2>&1 ) &
DAEMON_PID=$!
note "daemon started with PID $DAEMON_PID; log: $DAEMON_LOG"

sleep 10

if ! kill -0 "$DAEMON_PID" 2>/dev/null; then
  cat "$DAEMON_LOG" >&2
  fail "daemon exited within 10 seconds (config validation or early crash)"
fi
note "daemon still running after 10s"

kill "$DAEMON_PID" 2>/dev/null || true
wait "$DAEMON_PID" 2>/dev/null || true
DAEMON_PID=""
tmux kill-session -t "$TARGET_SESSION" 2>/dev/null || true
note "daemon stopped cleanly"

# ---------------------------------------------------------------------------
step "orcha setup --yes is idempotent (roles and conventions ✓; no new runes)"
# ---------------------------------------------------------------------------
SETUP2_OUT=$( cd "$PROJECT_DIR" && "$ORCHA_BIN" setup --yes 2>"${LOG_DIR}/setup2.stderr" ) \
  || { cat "${LOG_DIR}/setup2.stderr" >&2; fail "orcha setup --yes (re-run) exited non-zero"; }

note "second setup output:"
printf '%s\n' "$SETUP2_OUT" | sed 's/^/    /'

echo "$SETUP2_OUT" | grep -qE 'roles[[:space:]]+✓' \
  || fail "idempotent re-run: roles stage did not report ✓"
echo "$SETUP2_OUT" | grep -qE 'conventions[[:space:]]+✓' \
  || fail "idempotent re-run: conventions stage did not report ✓"

ROLE_COUNT=$(role_rune_keys | grep -c . || true)
[[ "$ROLE_COUNT" -eq 4 ]] \
  || fail "idempotent re-run changed the role-rune count; expected 4, got $ROLE_COUNT"
note "role-rune count unchanged at 4"

sbdd rune get conventions/main >/dev/null 2>&1 \
  || fail "idempotent re-run removed conventions/main"
note "conventions/main unchanged"

# ---------------------------------------------------------------------------
step "ROLES.md round-trip: write → modify → delete runes → re-hydrate from file"
# ---------------------------------------------------------------------------
ROLES_FILE="${PROJECT_DIR}/ROLES.md"
[[ -f "$ROLES_FILE" ]] || fail "ROLES.md was not written by the initial orcha setup run"
note "ROLES.md present ($(wc -l < "$ROLES_FILE") lines)"

MARKER="smoke-roundtrip-marker-$$"
python3 - "$ROLES_FILE" "$MARKER" <<'PYEOF'
import sys
path, marker = sys.argv[1], sys.argv[2]
with open(path) as f:
    content = f.read()
new_content = content.replace("\n---\n", f"\n\n{marker}\n\n---\n", 1)
if new_content == content:
    sys.exit("marker injection failed: no --- separator found")
with open(path, "w") as f:
    f.write(new_content)
PYEOF
note "injected marker $MARKER into the ROLES.md director section"

# Remove every role rune to simulate a fresh machine with only the repo files.
while read -r key; do
  [[ -n "$key" ]] || continue
  sbdd rune remove "$key" --silent >/dev/null \
    || fail "could not remove role rune $key before the re-hydration test"
  note "removed role rune: $key"
done < <(role_rune_keys)

ROLE_COUNT_AFTER_REMOVE=$(role_rune_keys | grep -c . || true)
[[ "$ROLE_COUNT_AFTER_REMOVE" -eq 0 ]] \
  || fail "expected 0 role runes after removal; got $ROLE_COUNT_AFTER_REMOVE"

SETUP3_OUT=$( cd "$PROJECT_DIR" && "$ORCHA_BIN" setup --yes 2>"${LOG_DIR}/setup3.stderr" ) \
  || { cat "${LOG_DIR}/setup3.stderr" >&2; fail "orcha setup --yes (re-hydrate) exited non-zero"; }

note "re-hydrate setup output:"
printf '%s\n' "$SETUP3_OUT" | sed 's/^/    /'

echo "$SETUP3_OUT" | grep -qE 'roles[[:space:]]+✓' \
  || fail "re-hydrate: roles stage did not report ✓"

ROLE_COUNT_REHYD=$(role_rune_keys | grep -c . || true)
[[ "$ROLE_COUNT_REHYD" -eq 4 ]] \
  || fail "re-hydrate: expected 4 role runes, got $ROLE_COUNT_REHYD"
note "4 role runes recreated"

sbdd rune get role/director --json \
  | python3 -c 'import json,sys; sys.exit(0 if sys.argv[1] in json.load(sys.stdin).get("body","") else 1)' "$MARKER" \
  || fail "re-hydrate: role/director body lacks the marker $MARKER (runes were rebuilt from the embedded list, not ROLES.md)"
note "role/director contains the injected marker — hydrated from ROLES.md ✓"

grep -qF "$MARKER" "$ROLES_FILE" \
  || fail "ROLES.md was overwritten by setup (it must not modify an existing file)"
note "ROLES.md unchanged ✓"

# ---------------------------------------------------------------------------
printf '\nSMOKE_BOOTSTRAP OK — %d steps passed.\nProject dir: %s\nDaemon log: %s\n' \
  "$STEP" "$PROJECT_DIR" "$DAEMON_LOG"
