# orcha Development Guide

## Build

`make build` compiles the binary quickly for local iteration. The embedded `commit` field
is set to `unknown`:

```bash
make build          # produces bin/orcha
./bin/orcha version
```

`tools/build.sh` produces a release binary with the actual commit SHA embedded. It
refuses to build when `git status --porcelain` reports dirty files — commit or stash
first:

```bash
tools/build.sh            # builds bin/orcha with embedded SHA, prints version
tools/build.sh --install  # also installs to ~/.local/bin (no sudo)
```

## Tests

```bash
make test
```

Tests live alongside source in `*_test.go` files. Run a single package:

```bash
go test ./cmd/orcha/...
go test ./internal/dispatch/...
```

## Dev loop

```bash
make run ARGS="daemon --once"   # one-shot dispatch; exits after processing the ready queue
make run ARGS="version"
```

## Runtime hints

A card carries a `runtime:<name>` label to route dispatch to a specific agent,
and a `role:<name>` label to pick which role implements it. Nothing is parsed
from the title or description — see `docs/WORKFLOW.md` §3 and §11 for the
complete label vocabulary.

```bash
bdd create "refactor dispatcher" --label role:programmer --label runtime:codex
```

`runtime:<name>` is not a fixed enum — it selects a configured agent name,
matched case-insensitively. The built-in agent names are `claude`, `codex`,
`claude-director`, and `codex-director`; `claude`, `codex`, and the director
pair have built-in defaults even if `agents:` omits them. `opencode`-family
agents have no built-in default and must be explicitly declared in `agents:`
before a `runtime:opencode...` label can dispatch to one. See
`docs/config.md` ("Built-in Defaults" and "`role:` / `runtime:` labels") for
the full agent configuration model. A `runtime:<name>` label where `<name>`
is not a configured agent name causes the card to be **skipped** — it is not
silently fallen back to the default.

When a card is missing a `role:` or `runtime:` label, the local-LLM
classifier picks a value and the daemon persists its choice as the label, so
classification happens at most once per card; if the classifier is
unavailable, dispatch defaults to `claude`.

## Conversation history

`orcha daemon` records agent conversation output under
`.orcha/conversation_history/`. Persistent rows live in
`.orcha/conversation_history/db.sqlite`; the SQLite schema has a `conversations` table
keyed by `bd_card_id` with raw and ANSI-stripped history, plus a `capture_state` table
that tracks active tmux log ingestion offsets.

This data is local-only runtime state and is gitignored. To inspect:

```bash
sqlite3 .orcha/conversation_history/db.sqlite \
  'select bd_card_id, length(raw_history), updated_at from conversations'
```

## Pointers

- [`AGENTS.md`](../AGENTS.md) — per-task workflow for implementer and reviewer agents
- [`ROLES.md`](../ROLES.md) — role scopes
- [`docs/WORKFLOW.md`](WORKFLOW.md) — task lifecycle and state machines
- [`prompts/director.md`](../prompts/director.md) — Director role kickoff prompt
- [`docs/config.md`](config.md) — full configuration reference
