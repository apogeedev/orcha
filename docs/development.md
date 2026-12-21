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

## Card agent selection

A card uses the project's `default_agent` unless it has an explicit
`agent:<name>` override. Use `role:<name>` to select the role. If the role is
missing, the local LLM classifier supplies it.

```bash
bdd create "refactor dispatcher" --label role:programmer --label agent:codex
```

The override selects a configured agent name. OpenCode agents must be declared
in `agents:`. Unknown names log a warning and use `default_agent`. Orcha
writes the runtime family, model and effort when it launches the agent.
See [card role and agent labels](config.md#card-role-and-agent-labels).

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
