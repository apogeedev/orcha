# orcha

`orcha` is a Go CLI for coordinating project work tracked in `bdd`.

The `bdd` card tracker is the source of truth for work planning and status in this repository.

## Getting started

Install dependencies and build the binary by following
[`docs/install.md`](docs/install.md).

## Common usage

### `orcha init`

Initialize a new orcha project in the current directory. Creates `.orcha/config.yaml`
and wires up the Claude Code pre-tool-use hook.

```bash
orcha init --name myproject
```

### `orcha setup`

Interactive bootstrap wizard. Run once after `orcha init` to finish configuring the
project for agent dispatch:

```bash
orcha setup
```

The wizard walks through four steps in order, skipping any that are already done:

1. **Roles** — detects existing role runes (`role/<tag>`); if any are missing, offers
   to create them (Director, Programmer, IT, QA) from the canonical text in `ROLES.md`.
   Prints `roles: ✓` if all four are already present.
2. **Conventions** — checks whether the `conventions/main` bdd rune exists; if not,
   offers to create usable default team conventions that you can customize later.
3. **Model** — checks whether the configured LLM model file exists on disk; if not,
   offers to download it (~6.7 GB main + ~0.25 GB MTP drafter). MTP speculative
   decoding requires a recent llama.cpp build (PR #22673 or later).
4. **binary** — checks whether `llama-server` is on PATH; if not, prints
   `brew install llama.cpp`.

Each stage prints `✓` or `✗` and a final summary lists what still needs attention.
The wizard is idempotent — safe to re-run. Pass `--yes` to accept all prompts
non-interactively (model download still requires `--pull-model`).

If the final summary shows all stages passing (✓), `orcha daemon` is ready to
dispatch work. Run `orcha doctor` to confirm if any stage shows ✗.

### `orcha daemon`

Run the orcha dispatcher daemon (foreground). Reads `.orcha/config.yaml` from the
current directory, manages a local `llama-server`, and dispatches ready `bdd` cards to
agent workers in tmux windows.

```bash
orcha daemon
```

### `orcha daemon --once`

Process the current ready set once and exit. Useful for smoke-checking your setup or
running in CI.

```bash
orcha daemon --once
```

### `orcha doctor`

Check (and optionally fix) your local orcha setup.

```bash
orcha doctor
orcha doctor --fix
```

### `orcha model pull`

Download the default local LLM model (~6.7 GB). Reads model settings from
`.orcha/config.yaml`.

```bash
orcha model pull
```

### `orcha version`

Print the orcha binary version and embedded commit SHA.

```bash
orcha version
```

## Release notes

### 2.0.0

orcha 2.0.0 supports only `bdd` as its issue tracker; support for the legacy `bd`
(beads/Dolt) tracker has been removed. Deployments on a pre-2.0 release that still use
`bd`/Dolt must migrate their issue data to bdd manually using the `bdd-migration` tool
from the bdd repo before upgrading.

## Configuration

orcha reads `.orcha/config.yaml` from the project root. Defaults work for most users
after running `orcha init`. See [`docs/config.md`](docs/config.md) for the full field
reference, agent registry syntax, and worked examples.

## More docs

- [`docs/install.md`](docs/install.md) — installation on a new machine
- [`docs/config.md`](docs/config.md) — full configuration reference
- [`docs/development.md`](docs/development.md) — build, test, dev loop, internals
- [`docs/troubleshooting.md`](docs/troubleshooting.md) — common problems and fixes
- [`docs/WORKFLOW.md`](docs/WORKFLOW.md) — task lifecycle and state machines
- [`AGENTS.md`](AGENTS.md) — per-task workflow for implementer and reviewer agents
- [`ROLES.md`](ROLES.md) — role scopes (Programmer, IT, QA, Director)
